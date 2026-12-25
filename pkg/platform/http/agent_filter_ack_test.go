package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// filterAckClient is an AgentClient whose agent answers /updatemockparams with
// headers and status, as a table row gives them.
func filterAckClient(t *testing.T, headers map[string]string, status int) *AgentClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/updatemockparams" {
			t.Errorf("the filter went to %q, not /agent/updatemockparams", r.URL.Path)
		}
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status >= 200 && status < 300 {
			_, _ = w.Write([]byte(`{"isSuccess":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":"refused"}`))
	}))
	t.Cleanup(srv.Close)
	return New(zap.NewNop(), nil, &config.Config{Agent: config.Agent{AgentURI: srv.URL + "/agent"}})
}

// SendFilterWithAck reads each per-call acknowledgement from the answer's
// own header, and only from the value it knows: an absent header, or one in
// other words (an older agent's), acknowledges nothing.
func TestSendFilterWithAckReadsEachAnswerHeader(t *testing.T) {
	every := map[string]string{
		models.TestRequestReadHeader:             models.TestRequestRead,
		models.AbsentPropagatedHeadersAckHeader:  models.AbsentPropagatedHeadersAckApplied,
		models.AbsentHeaderNamesAckHeader:        models.AbsentHeaderNamesAckV1,
		models.TolerateAbsentHeaderKeysAckHeader: models.TolerateAbsentHeaderKeysAckV1,
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    pkg.FilterAck
	}{
		{
			name: "no acknowledgement",
			want: pkg.FilterAck{},
		},
		{
			name:    "every acknowledgement",
			headers: every,
			want: pkg.FilterAck{
				TestRequestRead:          true,
				AbsentPropagatedApplied:  true,
				AbsentHeaderNames:        true,
				TolerateAbsentHeaderKeys: true,
			},
		},
		{
			name: "only the test request",
			headers: map[string]string{
				models.TestRequestReadHeader: models.TestRequestRead,
			},
			want: pkg.FilterAck{TestRequestRead: true},
		},
		{
			name: "an older agent's words",
			headers: map[string]string{
				models.TestRequestReadHeader:             "yes",
				models.AbsentPropagatedHeadersAckHeader:  "v0",
				models.AbsentHeaderNamesAckHeader:        "v0",
				models.TolerateAbsentHeaderKeysAckHeader: "v0",
			},
			want: pkg.FilterAck{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := filterAckClient(t, tc.headers, http.StatusOK)
			got, err := a.SendFilterWithAck(context.Background(), models.MockFilterParams{})
			if err != nil {
				t.Fatalf("SendFilterWithAck: %v", err)
			}
			if got != tc.want {
				t.Fatalf("SendFilterWithAck = %+v; want %+v", got, tc.want)
			}
		})
	}
}

// A call the agent refuses acknowledges nothing, and its refusal is returned.
func TestSendFilterWithAckReturnsTheAgentsRefusal(t *testing.T) {
	a := filterAckClient(t, map[string]string{
		models.TestRequestReadHeader: models.TestRequestRead,
	}, http.StatusServiceUnavailable)
	got, err := a.SendFilterWithAck(context.Background(), models.MockFilterParams{})
	if err == nil {
		t.Fatal("a refused filter succeeded")
	}
	if got != (pkg.FilterAck{}) {
		t.Fatalf("a refused filter acknowledged %+v", got)
	}
}
