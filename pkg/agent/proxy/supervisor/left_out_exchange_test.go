package supervisor

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestSanitizeHTTPExchangeName_StripsSecretsQueryAndControlChars(t *testing.T) {
	cases := []struct {
		name   string
		method string
		host   string
		target string
		want   string
	}{
		{
			name:   "origin form with query and fragment",
			method: "post",
			host:   "backend.local:8080",
			target: "/v1/config/bulk?api_key=super-secret-123&token=xyz#section",
			want:   "POST backend.local:8080/v1/config/bulk",
		},
		{
			name:   "origin form with fragment only",
			method: "GET",
			host:   "backend.local:8080",
			target: "/v1/docs#secret-fragment-token",
			want:   "GET backend.local:8080/v1/docs",
		},
		{
			name:   "path parameter jsessionid on leaf segment",
			method: "GET",
			host:   "ov.test:8080",
			target: "/ov/j3;jsessionid=SECRETJSESS",
			want:   "GET ov.test:8080/ov/j3",
		},
		{
			name:   "matrix parameters on multiple segments with query and fragment",
			method: "POST",
			host:   "ov.test:8080",
			target: "/api;v=1/users;jsessionid=SECRETJSESS/profile;tok=SECRET2?q=1#frag",
			want:   "POST ov.test:8080/api/users/profile",
		},
		{
			name:   "root path parameter",
			method: "GET",
			host:   "ov.test:8080",
			target: "/;jsessionid=SECRETJSESS",
			want:   "GET ov.test:8080/",
		},
		{
			name:   "absolute form with userinfo path parameter and query",
			method: "GET",
			host:   "",
			target: "http://admin:hunter2@ov.test:8080/ov/j3;jsessionid=SECRETJSESS?auth=bearer-token#frag",
			want:   "GET ov.test:8080/ov/j3",
		},
		{
			name:   "percent-encoded query param delimiter uppercase",
			method: "GET",
			host:   "ov.test:8080",
			target: "/ov/j4%3Ftoken=SECRETENC",
			want:   "GET ov.test:8080/ov/j4",
		},
		{
			name:   "percent-encoded query param delimiter lowercase",
			method: "GET",
			host:   "ov.test:8080",
			target: "/ov/j4%3ftoken=SECRETENC",
			want:   "GET ov.test:8080/ov/j4",
		},
		{
			name:   "percent-encoded path param delimiter",
			method: "GET",
			host:   "ov.test:8080",
			target: "/ov/j5%3Bjsessionid=SECRETENC",
			want:   "GET ov.test:8080/ov/j5",
		},
		{
			name:   "percent-encoded fragment delimiter",
			method: "GET",
			host:   "ov.test:8080",
			target: "/ov/j6%23secret-frag",
			want:   "GET ov.test:8080/ov/j6",
		},
		{
			name:   "userinfo containing semicolon before at sign",
			method: "GET",
			host:   "admin:SuperSecret;x@orders.internal:8080",
			target: "/v1/orders",
			want:   "GET orders.internal:8080/v1/orders",
		},
		{
			name:   "userinfo containing query delimiter before at sign",
			method: "GET",
			host:   "admin:SuperSecret?x@orders.internal:8080",
			target: "/v1/orders",
			want:   "GET orders.internal:8080/v1/orders",
		},
		{
			name:   "malformed absolute url fallback with semicolon userinfo",
			method: "GET",
			host:   "",
			target: "http://admin:SuperSecret;x%ZZ@orders.internal/v1/orders?q=secret",
			want:   "GET orders.internal/v1/orders",
		},
		{
			name:   "absolute form with userinfo and query",
			method: "GET",
			host:   "",
			target: "http://admin:hunter2@service.internal:9090/v2/items?auth=bearer-token",
			want:   "GET service.internal:9090/v2/items",
		},
		{
			name:   "host header with embedded credentials and CRLF",
			method: "PUT",
			host:   "user:pass@api.local:443\r\nX-Injected: bad",
			target: "/v1/state\r\n?secret=1",
			want:   "PUT api.local:443/v1/state",
		},
		{
			name:   "connect authority form",
			method: "CONNECT",
			host:   "",
			target: "user:pass@proxy.local:443",
			want:   "CONNECT proxy.local:443",
		},
		{
			name:   "connect userinfo with encoded query delimiter before at sign",
			method: "CONNECT",
			host:   "",
			target: "SECRETU:SE%3FCRETP@api.test:443",
			want:   "CONNECT api.test:443",
		},
		{
			name:   "connect userinfo with encoded fragment delimiter before at sign",
			method: "CONNECT",
			host:   "",
			target: "SECRETU:SE%23CRETP@api.test:443",
			want:   "CONNECT api.test:443",
		},
		{
			name:   "host userinfo with raw slash before at sign",
			method: "GET",
			host:   "SECRETU:SE/CRETP@api.test",
			target: "/x",
			want:   "GET api.test/x",
		},
		{
			name:   "malformed absolute url userinfo with raw slash before at sign",
			method: "GET",
			host:   "",
			target: "http://SECRETU:SE/CRETP@api.test/x",
			want:   "GET api.test/x",
		},
		{
			name:   "absolute url user-only userinfo with CR before at sign",
			method: "GET",
			host:   "",
			target: "http://admin\rpw@h/x",
			want:   "GET h/x",
		},
		{
			name:   "absolute url user-only userinfo with LF before at sign",
			method: "GET",
			host:   "",
			target: "http://admin\npw@h/x",
			want:   "GET h/x",
		},
		{
			name:   "absolute url user-only userinfo with CRLF before at sign",
			method: "GET",
			host:   "",
			target: "http://admin\r\npw@h/x",
			want:   "GET h/x",
		},
		{
			name:   "absolute url user-only userinfo with NEL before at sign",
			method: "GET",
			host:   "",
			target: "http://admin\u0085pw@h/x",
			want:   "GET h/x",
		},
		{
			name:   "absolute url numeric-password userinfo with CR before at sign",
			method: "GET",
			host:   "",
			target: "http://admin:1234\r5678@h/x",
			want:   "GET h/x",
		},
		{
			name:   "absolute url numeric-password userinfo with LF before at sign",
			method: "GET",
			host:   "",
			target: "http://admin:1234\n5678@h/x",
			want:   "GET h/x",
		},
		{
			name:   "absolute url numeric-password userinfo with NEL before at sign",
			method: "GET",
			host:   "",
			target: "http://admin:1234\u00855678@h/x",
			want:   "GET h/x",
		},
		{
			name:   "https url user-only userinfo with LF and port before at sign",
			method: "GET",
			host:   "",
			target: "https://admin\npw@h:8443/x",
			want:   "GET h:8443/x",
		},
		{
			name:   "scheme-relative user-only userinfo with CR before at sign",
			method: "GET",
			host:   "",
			target: "//admin\rpw@h/x",
			want:   "GET h/x",
		},
		{
			name:   "scheme-relative user-only userinfo with LF before at sign",
			method: "GET",
			host:   "",
			target: "//admin\npw@h/x",
			want:   "GET h/x",
		},
		{
			name:   "scheme-relative user-only userinfo with NEL before at sign",
			method: "GET",
			host:   "",
			target: "//admin\u0085pw@h/x",
			want:   "GET h/x",
		},
		{
			name:   "control char and space inside percent-encoded delimiters",
			method: "GET",
			host:   "api.test",
			target: "/v1/a% 3Bjsessionid=SECRETJSESS/b%\x013Ftoken=SECRETENC",
			want:   "GET api.test/v1/a/b",
		},
		{
			name:   "double-encoded query delimiter stripped",
			method: "GET",
			host:   "api.test",
			target: "/v1/a%253Ftoken=SECRETENC",
			want:   "GET api.test/v1/a",
		},
		{
			name:   "encoded crlf and unicode nel stripped",
			method: "GET",
			host:   "api.test",
			target: "/v1/a%0d%0aSECRETENC",
			want:   "GET api.test/v1/a",
		},
		{
			name:   "unicode nel line break stripped",
			method: "GET",
			host:   "api.test",
			target: "/v1/a\u0085SECRETENC",
			want:   "GET api.test/v1/a",
		},
		{
			name:   "nested url userinfo in path stripped",
			method: "GET",
			host:   "api.test",
			target: "/proxy/http://SECRETU:SECRETP@inner.test/x",
			want:   "GET api.test/proxy/http://inner.test/x",
		},
		{
			name:   "nested url userinfo with encoded query delimiter stripped before cut",
			method: "GET",
			host:   "api.test",
			target: "/proxy/http://SECRETU:SE%3FCRETP@inner.test/x",
			want:   "GET api.test/proxy/http://inner.test/x",
		},
		{
			name:   "nested url userinfo with encoded fragment delimiter stripped before cut",
			method: "GET",
			host:   "api.test",
			target: "/proxy/http://SECRETU:SE%23CRETP@inner.test/x",
			want:   "GET api.test/proxy/http://inner.test/x",
		},
		{
			name:   "encoded nested url userinfo with encoded query delimiter stripped",
			method: "GET",
			host:   "api.test",
			target: "/proxy/http%3A%2F%2FSECRETU:SE%3FCRETP%40inner.test%2Fx",
			want:   "GET api.test/proxy/http%3A%2F%2Finner.test%2Fx",
		},
		{
			name:   "encoded nested url userinfo in path stripped",
			method: "GET",
			host:   "api.test",
			target: "/fetch/https%3A%2F%2FSECRETU%3ASECRETP%40inner.test%2Fx",
			want:   "GET api.test/fetch/https%3A%2F%2Finner.test%2Fx",
		},
		{
			name:   "utf8 expanding rune before encoded nested url does not panic",
			method: "GET",
			host:   "api.test",
			target: "/\u023A%3a%2f%2f",
			want:   "GET api.test/\u023A%3a%2f%2f",
		},
		{
			name:   "utf8 expanding rune inside encoded nested userinfo does not panic",
			method: "GET",
			host:   "api.test",
			target: "/http%3a%2f%2f\u023A\u023ESECRETU%40inner.test%2Fx",
			want:   "GET api.test/http%3a%2f%2finner.test%2Fx",
		},
		{
			name:   "utf8 shrinking kelvin rune before encoded nested userinfo still strips secret",
			method: "GET",
			host:   "api.test",
			target: "/\u212A\u212A%3a%2f%2fSECRETU:SECRETP%40h",
			want:   "GET api.test/\u212A\u212A%3a%2f%2fh",
		},
		{
			name:   "asterisk target with host",
			method: "OPTIONS",
			host:   "api.test",
			target: "*",
			want:   "OPTIONS api.test *",
		},
		{
			name:   "long path is bounded",
			method: "GET",
			host:   "backend.local",
			target: "/" + strings.Repeat("a", 300) + "?secret=never",
			want:   "GET backend.local/" + strings.Repeat("a", maxExchangeNameBytes-len("GET backend.local/")),
		},
		{
			name:   "invalid method rejected",
			method: "GET\r\nInjected",
			host:   "backend.local",
			target: "/ok",
			want:   "",
		},
		{
			name:   "bearer header fragment rejected",
			method: "Bearer",
			host:   "backend.local",
			target: "eyJhbGciOiJIUzI1NiJ9.secret-jwt",
			want:   "",
		},
		{
			name:   "numeric non-method token rejected",
			method: "123",
			host:   "bytes",
			target: "/x",
			want:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeHTTPExchangeName(tc.method, tc.host, tc.target)
			if got != tc.want {
				t.Fatalf("SanitizeHTTPExchangeName(%q, %q, %q) = %q, want %q", tc.method, tc.host, tc.target, got, tc.want)
			}
			for _, forbidden := range []string{"super-secret", "SuperSecret", "hunter2", "bearer-token", "secret=", "user:pass", "secret-jwt", "SECRETJSESS", "SECRETENC", "SECRET2", "SECRETU", "SECRETP", "jsessionid", "secret-frag", "\r", "\n"} {
				if strings.Contains(got, forbidden) {
					t.Fatalf("sanitized exchange name %q leaked %q", got, forbidden)
				}
			}
			if len(got) > maxExchangeNameBytes {
				t.Fatalf("len(%q) = %d > %d", got, len(got), maxExchangeNameBytes)
			}
		})
	}

	// SanitizeExchangeName must also strip path parameters, encoded delimiters, and fragments.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"GET ov.test:8080/ov/j3;jsessionid=SECRETJSESS", "GET ov.test:8080/ov/j3"},
		{"GET ov.test:8080;jsessionid=SECRETJSESS/v1", "GET ov.test:8080/v1"},
		{"GET ov.test:8080/ov/j4%3Ftoken=SECRETENC", "GET ov.test:8080/ov/j4"},
		{"GET ov.test:8080/v1/doc#secret-frag", "GET ov.test:8080/v1/doc"},
		{"GET http://admin:SuperSecret?x@orders.internal/v1/orders", "GET orders.internal/v1/orders"},
		{"GET admin:SuperSecret;x@orders.internal:8080/v1/orders", "GET orders.internal:8080/v1/orders"},
		{"OPTIONS api.test *", "OPTIONS api.test *"},
		{"GET 0/", "GET 0/"},
		{"CONNECT SECRETU:SE%3FCRETP@api.test:443", "CONNECT api.test:443"},
		{"CONNECT SECRETU:SE\rCRETP@api.test:443", "CONNECT api.test:443"},
		{"CONNECT SECRETU:SE\nCRETP@api.test:443", "CONNECT api.test:443"},
		{"CONNECT SECRETU:SE\u0085CRETP@api.test:443", "CONNECT api.test:443"},
		{"GET SECRETU:SE\rCRETP@api.test/x", "GET api.test/x"},
		{"GET http://SECRETU:SE\rCRETP@api.test/x", "GET api.test/x"},
		{"GET //SECRETU:SE\u0085CRETP@api.test/x", "GET api.test/x"},
	} {
		if got := SanitizeExchangeName(tc.raw); got != tc.want {
			t.Fatalf("SanitizeExchangeName(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Line breaks (CR, LF, NEL) inside userinfo must never cut ahead of '@'
	// and leak credentials across CONNECT, Host, absolute-form, scheme-relative,
	// and nested-URL path targets.
	for _, tc := range []struct {
		name   string
		method string
		host   string
		target string
		want   string
	}{
		{"connect_cr", "CONNECT", "", "SECRETU:SE\rCRETP@api.test:443", "CONNECT api.test:443"},
		{"connect_lf", "CONNECT", "", "SECRETU:SE\nCRETP@api.test:443", "CONNECT api.test:443"},
		{"connect_nel", "CONNECT", "", "SECRETU:SE\u0085CRETP@api.test:443", "CONNECT api.test:443"},
		{"host_cr", "GET", "SECRETU:SE\rCRETP@api.test", "/x", "GET api.test/x"},
		{"host_lf", "GET", "SECRETU:SE\nCRETP@api.test", "/x", "GET api.test/x"},
		{"host_nel", "GET", "SECRETU:SE\u0085CRETP@api.test", "/x", "GET api.test/x"},
		{"abs_cr", "GET", "", "http://SECRETU:SE\rCRETP@api.test/x?tok=SECRETQ", "GET api.test/x"},
		{"abs_lf", "GET", "", "http://SECRETU:SE\nCRETP@api.test/x", "GET api.test/x"},
		{"abs_nel", "GET", "", "http://SECRETU:SE\u0085CRETP@api.test/x", "GET api.test/x"},
		{"schemerel_cr", "GET", "", "//SECRETU:SE\rCRETP@api.test/x", "GET api.test/x"},
		{"schemerel_lf", "GET", "", "//SECRETU:SE\nCRETP@api.test/x", "GET api.test/x"},
		{"schemerel_nel", "GET", "", "//SECRETU:SE\u0085CRETP@api.test/x", "GET api.test/x"},
		{"nested_path_cr", "GET", "outer.test", "/proxy/http://SECRETU:SE\rCRETP@inner.test/x", "GET outer.test/proxy/http://inner.test/x"},
		{"nested_path_nel", "GET", "outer.test", "/proxy/http://SECRETU:SE\u0085CRETP@inner.test/x", "GET outer.test/proxy/http://inner.test/x"},
		{"nested_path_split_scheme_cr", "GET", "outer.test", "/proxy/http: //SECRETU:SE\rCRETP@inner.test/x", "GET outer.test/proxy/http://inner.test/x"},
		{"nested_path_encoded_split_scheme_cr", "GET", "outer.test", "/proxy/http%3A %2F%2FSECRETU:SE\rCRETP%40inner.test/x", "GET outer.test/proxy/http%3A%2F%2Finner.test/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeHTTPExchangeName(tc.method, tc.host, tc.target)
			if strings.Contains(got, "SECRET") {
				t.Fatalf("leaked secret: got=%q", got)
			}
			if got != tc.want {
				t.Fatalf("SanitizeHTTPExchangeName(%q, %q, %q) = %q, want %q", tc.method, tc.host, tc.target, got, tc.want)
			}
		})
	}

	// SanitizeExchangeName must preserve legitimate '@' segments in paths and
	// still strip CR/LF/NEL-bearing userinfo in host position.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"GET registry.npmjs.org/@scope/pkg", "GET registry.npmjs.org/@scope/pkg"},
		{"GET api.test/users/@alice", "GET api.test/users/@alice"},
		{"GET api.test/it@em", "GET api.test/it@em"},
		{"GET outer.test/proxy/http://registry.npmjs.org/@scope/pkg", "GET outer.test/proxy/http://registry.npmjs.org/@scope/pkg"},
		{"GET SECRETU:SE\rCRETP@api.test/users/@alice", "GET api.test/users/@alice"},
		{"GET SECRETU:SE\u0085CRETP@api.test/users/@alice", "GET api.test/users/@alice"},
	} {
		got := SanitizeExchangeName(tc.raw)
		if strings.Contains(got, "SECRET") || got != tc.want {
			t.Fatalf("SanitizeExchangeName(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if idemp := SanitizeExchangeName(SanitizeHTTPExchangeName("GET", "registry.npmjs.org", "/@scope/pkg")); idemp != "GET registry.npmjs.org/@scope/pkg" {
		t.Fatalf("SanitizeExchangeName idempotency failed for @-path: got %q", idemp)
	}

	// SanitizeExchangeName must reject non-HTTP secret fragments (no raw fallback).
	for _, raw := range []string{
		"Bearer eyJ-live-token",
		"Basic dXNlcjpwYXNz",
		"password super-secret-pw",
		"user:pass@secret.host/path",
		"123 bytes",
	} {
		if got := SanitizeExchangeName(raw); got != "" {
			t.Fatalf("SanitizeExchangeName(%q) = %q, want empty string", raw, got)
		}
	}
}

func TestSanitizeHTTPExchangeName_RandomizedSecretPlacements(t *testing.T) {
	rng := rand.New(rand.NewSource(20261210))
	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "TRACE"}
	userinfos := []string{
		"SECRETU:SECRETP@", "SECRETU@", "SECRETU:SE;CRETP@", "SECRETU:SE%3BCRETP@",
		"SECRETU:SE%3FCRETP@", "SECRETU:SE%23CRETP@", "SECRETU:SE/CRETP@",
		"SECRETU:SE% 3FCRETP@", "SECRETU:SE%\x013BCRETP@",
		"SECRETU:SE\rCRETP@", "SECRETU:SE\nCRETP@", "SECRETU:SE\u0085CRETP@",
	}
	hosts := []string{"api.test", "api.test:8443", "[::1]:8080", "10.0.0.1"}
	segs := []string{"a", "v1", "orders", "x.y", "~u", "it@em"}
	suffixes := []string{
		"?token=SECRETQ", "#frag=SECRETF", "%3Ftoken=SECRETE", "%23SECRETE",
		"%253Ftoken=SECRETDBL", "%0d%0aSECRETCRLF", ";jsessionid=SECRETJ",
		"%3Bjsessionid=SECRETJ", "% 3Bjsessionid=SECRETJ", "%\x013Ftoken=SECRETCTL",
	}

	checkOut := func(in, out string) {
		t.Helper()
		if strings.Contains(out, "SECRET") {
			t.Fatalf("sanitizer leaked secret: in=%q out=%q", in, out)
		}
		if out == "" {
			return
		}
		lo := strings.ToLower(out)
		for _, bad := range []string{"?", "#", ";", "%3f", "%23", "%3b", "%0d", "%0a"} {
			if strings.Contains(lo, bad) {
				t.Fatalf("sanitizer kept delimiter %q: in=%q out=%q", bad, in, out)
			}
		}
		sp := strings.IndexByte(out, ' ')
		if sp <= 0 {
			t.Fatalf("missing method separator: in=%q out=%q", in, out)
		}
		rest := out[sp+1:]
		hostPart := rest
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			hostPart = rest[:i]
		}
		if strings.Contains(hostPart, "@") {
			t.Fatalf("userinfo survived in host part: in=%q out=%q", in, out)
		}
	}

	for i := 0; i < 10000; i++ {
		m := methods[rng.Intn(len(methods))]
		h := hosts[rng.Intn(len(hosts))]
		u := userinfos[rng.Intn(len(userinfos))]
		var path strings.Builder
		for k := 0; k < 1+rng.Intn(3); k++ {
			path.WriteByte('/')
			path.WriteString(segs[rng.Intn(len(segs))])
			if rng.Intn(3) == 0 {
				path.WriteString(suffixes[6+rng.Intn(4)])
			}
		}
		if rng.Intn(2) == 0 {
			path.WriteString(suffixes[rng.Intn(len(suffixes))])
		}
		var hostHdr, target string
		switch rng.Intn(5) {
		case 0:
			hostHdr, target = h, path.String()
		case 1:
			hostHdr, target = u+h, path.String()
		case 2:
			hostHdr, target = "", "http://"+u+h+path.String()
		case 3:
			hostHdr, target = h, "https://"+u+h+path.String()
		case 4:
			hostHdr, target = "", "//"+u+h+path.String()
		}
		out := SanitizeHTTPExchangeName(m, hostHdr, target)
		checkOut(m+"|"+hostHdr+"|"+target, out)
		if idemp := SanitizeExchangeName(out); idemp != out {
			t.Fatalf("SanitizeExchangeName not idempotent: out=%q re-sanitized=%q", out, idemp)
		}
	}
	for _, u := range userinfos {
		out := SanitizeHTTPExchangeName("CONNECT", "", u+"api.test:443")
		checkOut("CONNECT|"+u, out)
		if out != "CONNECT api.test:443" {
			t.Fatalf("CONNECT %q -> %q, want CONNECT api.test:443", u, out)
		}
	}
}

func TestReportLeftOutNamedAndStoppedOnNamed_LogAndHookWithoutGrowingSession(t *testing.T) {
	if n := unsafe.Sizeof(Session{}); n > 640 {
		t.Fatalf("Session size = %d B, exceeds 640 B size class", n)
	}
	ResetLeftOutWarningsForTest()

	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)

	type hookEvent struct {
		kind     models.Kind
		exchange string
		reason   string
	}
	var got []hookEvent
	ctx := WithLeftOutHook(context.Background(), func(kind models.Kind, exchange, reason string) {
		got = append(got, hookEvent{kind: kind, exchange: exchange, reason: reason})
	})

	sess := &Session{
		Logger:       logger,
		ClientConnID: "conn-leftout-1",
		Ctx:          ctx,
	}

	now := time.Now()
	// 1. ReportLeftOut on a mock with HTTPReq auto-extracts and sanitizes exchange name.
	sess.ReportLeftOut(&models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: now,
			ResTimestampMock: now,
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://alice:pw@config.local:80/v1/boot?token=leak-me",
				Header: map[string]string{
					"Host":          "config.local:80",
					"Authorization": "Bearer top-secret-bearer",
					"Cookie":        "sid=top-secret-cookie",
				},
				Body: `{"password":"top-secret-body"}`,
			},
		},
	}, "capture hole in response")

	// 2. ReportStoppedOnNamed sanitizes raw input and logs + notifies hook.
	sess.ReportStoppedOnNamed(models.HTTP, now, "GET user:pw@refresh.local:80/v1/refresh?key=leak-key", "http decode error: bad frame")

	if len(got) != 2 {
		t.Fatalf("hook received %d events (%+v), want 2", len(got), got)
	}
	if got[0].exchange != "POST config.local:80/v1/boot" {
		t.Fatalf("event[0].exchange = %q, want %q", got[0].exchange, "POST config.local:80/v1/boot")
	}
	if got[1].exchange != "GET refresh.local:80/v1/refresh" {
		t.Fatalf("event[1].exchange = %q, want %q", got[1].exchange, "GET refresh.local:80/v1/refresh")
	}

	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("logged %d entries, want 2", len(entries))
	}
	if entries[0].ContextMap()["exchange"] != "POST config.local:80/v1/boot" {
		t.Fatalf("log[0] exchange = %v, want POST config.local:80/v1/boot", entries[0].ContextMap()["exchange"])
	}
	if entries[1].ContextMap()["exchange"] != "GET refresh.local:80/v1/refresh" {
		t.Fatalf("log[1] exchange = %v, want GET refresh.local:80/v1/refresh", entries[1].ContextMap()["exchange"])
	}
	for i, e := range entries {
		for k, v := range e.ContextMap() {
			s := ""
			if vs, ok := v.(string); ok {
				s = vs
			}
			for _, secret := range []string{"leak-me", "leak-key", "top-secret", "alice:pw", "user:pw"} {
				if strings.Contains(s, secret) {
					t.Fatalf("log[%d] field %q leaked %q: %q", i, k, secret, s)
				}
			}
		}
	}
}
