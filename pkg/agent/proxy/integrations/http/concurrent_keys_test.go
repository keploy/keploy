package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestHTTPConcurrentKeysRegistered(t *testing.T) {
	keys, ok := models.ConcurrentKeysOf(models.HTTP)
	if !ok {
		t.Fatal("models.HTTP ConcurrentKeys not registered")
	}

	makeMock := func(name, method, rawURL string, hdr map[string]string, reqBody, respBody string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    rawURL,
					Header: hdr,
					Body:   reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       respBody,
				},
			},
		}
	}

	mA := makeMock("mock-a", "GET", "http://127.0.0.1:19091/slow/s-a", map[string]string{"Host": "127.0.0.1:19091", "X-Request-Id": "req-1"}, "", `{"id":"s-a"}`)
	mB := makeMock("mock-b", "GET", "http://127.0.0.1:19091/slow/s-b", map[string]string{"Host": "127.0.0.1:19091", "X-Request-Id": "req-2"}, "", `{"id":"s-b"}`)
	mSame1 := makeMock("mock-s1", "GET", "http://127.0.0.1:19091/shared", map[string]string{"Host": "127.0.0.1:19091", "X-Request-Id": "aaa", "Traceparent": "00-111-222-01"}, "", `{"val":"A"}`)
	mSame2 := makeMock("mock-s2", "GET", "http://127.0.0.1:19091/shared", map[string]string{"Host": "127.0.0.1:19091", "X-Request-Id": "bbb", "Traceparent": "00-333-444-01"}, "", `{"val":"B"}`)

	// Distinguishable requests share Statement but have distinct Request keys.
	stA, okA := keys.Statement(mA)
	stB, okB := keys.Statement(mB)
	if !okA || !okB || stA != stB {
		t.Fatalf("Statement(mA)=(%q,%v) Statement(mB)=(%q,%v), want equal non-empty statements", stA, okA, stB, okB)
	}
	reqA, _ := keys.Request(mA, nil)
	reqB, _ := keys.Request(mB, nil)
	if reqA == reqB {
		t.Fatalf("distinct paths /slow/s-a and /slow/s-b produced equal Request key %q", reqA)
	}

	// Same request differing only in flaky headers MUST produce equal Request keys
	// and distinct Answer keys so settlement detects ambiguity.
	reqS1, _ := keys.Request(mSame1, nil)
	reqS2, _ := keys.Request(mSame2, nil)
	if reqS1 != reqS2 {
		t.Fatalf("same request differing only in flaky headers produced different Request keys:\n  %q\n  %q", reqS1, reqS2)
	}
	ansS1, okAns1 := keys.Answer(mSame1, nil)
	ansS2, okAns2 := keys.Answer(mSame2, nil)
	if !okAns1 || !okAns2 || ansS1 == ansS2 {
		t.Fatalf("Answer(mSame1)=(%q,%v) Answer(mSame2)=(%q,%v), want distinct answers", ansS1, okAns1, ansS2, okAns2)
	}

	// Shareable checks: clean mock is shareable; nil HTTPReq or noise/variables/clocks are not.
	if ok, why := keys.Shareable(mA); !ok {
		t.Fatalf("clean HTTP mock should be shareable, got why=%q", why)
	}
	if _, ok := keys.Statement(&models.Mock{Name: "empty", Kind: models.HTTP}); ok {
		t.Fatal("nil HTTPReq mock must not have a Statement key")
	}
	noisy := makeMock("noisy", "POST", "http://127.0.0.1:19091/items", map[string]string{"Host": "127.0.0.1:19091"}, `{"x":1}`, `{"ok":true}`)
	noisy.Spec.ReqBodyNoise = map[string][]string{"body.x": {}}
	if ok, why := keys.Shareable(noisy); ok || why != "noise" {
		t.Fatalf("noisy HTTP mock Shareable = (%v, %q), want (false, noise)", ok, why)
	}
}
