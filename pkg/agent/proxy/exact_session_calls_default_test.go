package proxy

import (
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func postSessionCall(name string, at time.Duration, host, path, body string, stated bool) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: exactT0.Add(at),
			ResTimestampMock: exactT0.Add(at + 5*time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://" + host + path,
				Header:     map[string]string{"Host": host},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(body)),
				},
				Body: body,
			},
		},
	}
	if stated {
		m.Spec.Metadata = map[string]string{
			"type":                     models.HTTPClient,
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		}
	}
	m.DeriveLifetime()
	return m
}

// In default mode (KEPLOY_PROVEN unset), a pool recording covered by a
// keploy.yaml sessionCalls rule (exact, pathPrefix, or method-less) is served
// reusably inside every test -- both with and without background rules -- while
// an undeclared pool recording stays refused. Under KEPLOY_PROVEN=1, prefix
// and method-less rules keep refusing inside a test.
func TestDefaultSessionCallsPrefixAndMethodlessServedReusableInTest(t *testing.T) {
	rawToken := "POST /oauth/token HTTP/1.1\r\nHost: auth\r\nContent-Length: 0\r\n\r\n"
	rawOther := "POST /other HTTP/1.1\r\nHost: auth\r\nContent-Length: 0\r\n\r\n"

	cases := []struct {
		name   string
		rule   models.SessionCallRule
		stated bool
		bg     bool
	}{
		{name: "exact_post", rule: models.SessionCallRule{Host: "auth", Method: "POST", PathPrefix: "/oauth/token"}, stated: true},
		{name: "prefix_post", rule: models.SessionCallRule{Host: "auth", Method: "POST", PathPrefix: "/oauth"}, stated: true},
		{name: "methodless", rule: models.SessionCallRule{Host: "auth", PathPrefix: "/oauth/token"}, stated: true},
		{name: "pre_tag_exact", rule: models.SessionCallRule{Host: "auth", Method: "POST", PathPrefix: "/oauth/token"}, stated: false},
		{name: "prefix_with_background", rule: models.SessionCallRule{Host: "auth", Method: "POST", PathPrefix: "/oauth"}, stated: true, bg: true},
		{name: "methodless_with_background", rule: models.SessionCallRule{Host: "auth", PathPrefix: "/oauth/token"}, stated: true, bg: true},
	}
	for _, tc := range cases {
		t.Run("default/"+tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			declareSessionCalls(t, tc.rule)

			tok := postSessionCall("mock-token", 0, "auth", "/oauth/token", "tok-1", tc.stated)
			other := postSessionCall("mock-other", time.Second, "auth", "/other", "other-1", true)
			mm := stagedManager(t, nil, []*models.Mock{tok, other})
			mm.SetPoolNames([]string{"mock-token", "mock-other"})
			if tc.bg {
				mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"mock-token", "mock-other"}, nil)
				mm.ServeExactPool(models.PoolKeyNone, []string{"mock-token", "mock-other"})
			} else {
				mm.ServeExactPool("k", []string{"mock-token", "mock-other"})
			}

			mm.ServeExactTest("test-2", nil)
			for i := 0; i < 2; i++ {
				if got, r := httpMissSend(t, mm, rawToken); got != "tok-1" {
					t.Fatalf("test-2 call %d got %q (miss %+v); want tok-1", i+1, got, r)
				}
			}
			if !tc.bg {
				if got, r := httpMissSend(t, mm, rawOther); r == nil {
					t.Fatalf("undeclared /other was served in test-2: %q", got)
				}
			}
			if tc.bg {
				mm.ServeExactPool(models.PoolKeyNone, []string{"mock-token", "mock-other"})
			} else {
				mm.ServeExactPool("k", []string{"mock-token", "mock-other"})
			}
			mm.ServeExactTest("test-3", nil)
			if got, r := httpMissSend(t, mm, rawToken); got != "tok-1" {
				t.Fatalf("test-3 got %q (miss %+v); want tok-1", got, r)
			}
		})
	}

	t.Run("proven_on/prefix_still_refused", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		declareSessionCalls(t, models.SessionCallRule{Host: "auth", Method: "POST", PathPrefix: "/oauth"})
		tok := postSessionCall("mock-token", 0, "auth", "/oauth/token", "tok-1", true)
		mm := stagedManager(t, nil, []*models.Mock{tok})
		mm.SetPoolNames([]string{"mock-token"})
		mm.ServeExactPool("k", []string{"mock-token"})
		mm.ServeExactTest("test-2", nil)
		if got, r := httpMissSend(t, mm, rawToken); r == nil {
			t.Fatalf("KEPLOY_PROVEN=1 served prefix-only sessionCall in test-2: %q", got)
		}
	})
}
