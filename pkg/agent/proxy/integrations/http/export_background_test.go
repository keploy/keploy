package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.uber.org/zap"
)

// CheckBackgroundCallForTest exposes HTTP.backgroundCall to package http_test
// tests that wire a real proxy.MockManager + proxy.ExactPoolWindow.
func CheckBackgroundCallForTest(ctx context.Context, method, rawURL string, hdr nethttp.Header, body []byte, mockDb integrations.MockMemDb, mark integrations.CallRound) bool {
	return CheckBackgroundCallAtForTest(ctx, method, rawURL, hdr, body, time.Time{}, mockDb, mark)
}

// CheckBackgroundCallAtForTest exposes HTTP.backgroundCall with an explicit
// arrival timestamp so tests can verify bare-epoch tracking via CallSpansOf.
func CheckBackgroundCallAtForTest(ctx context.Context, method, rawURL string, hdr nethttp.Header, body []byte, arrived time.Time, mockDb integrations.MockMemDb, mark integrations.CallRound) bool {
	return CheckBackgroundCallWithOptionsForTest(ctx, method, rawURL, hdr, body, arrived, mockDb, mark, nil)
}

// CheckBackgroundCallWithOptionsForTest exposes HTTP.backgroundCall with
// explicit arrival timestamp and urlNoise regexes.
func CheckBackgroundCallWithOptionsForTest(ctx context.Context, method, rawURL string, hdr nethttp.Header, body []byte, arrived time.Time, mockDb integrations.MockMemDb, mark integrations.CallRound, urlNoise []string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	h := &HTTP{Logger: zap.NewNop()}
	input := &req{
		method:  method,
		url:     u,
		header:  hdr,
		body:    body,
		arrived: arrived,
	}
	ok, _, _ := h.backgroundCall(ctx, input, mockDb, mockDb, mark, false, nil, nil, urlNoise)
	return ok
}
