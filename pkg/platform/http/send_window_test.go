package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestAgentClient_BeforeSimulateReanchorAndAfterSimulateWithLag(t *testing.T) {
	at := time.Date(2026, 12, 8, 16, 10, 21, 667482000, time.UTC)
	a, paths, bodies := realAgent(t, 0, nil)

	// realAgent answers bare 200 OK with empty body -> fails closed to reanchored=false.
	reanchored, err := a.BeforeSimulateReanchor(context.Background(), &at, "test-set-3", "get-check-time-3")
	require.NoError(t, err)
	require.False(t, reanchored, "bare 200 OK without reanchored:true must fail closed to false")
	require.NoError(t, a.AfterSimulateWithLag(context.Background(), "get-check-time-3", "test-set-3", 975800*time.Microsecond))

	require.Equal(t, []string{"POST /hooks/before-simulate", "POST /hooks/after-simulate"}, *paths)

	var beforeReq models.BeforeSimulateRequest
	require.NoError(t, json.Unmarshal([]byte((*bodies)[0]), &beforeReq))
	require.Equal(t, models.BeforeSimulateRequest{
		TimeStamp:    at,
		TestSetID:    "test-set-3",
		TestCaseName: "get-check-time-3",
		Reanchor:     true,
	}, beforeReq)

	var afterReq models.AfterSimulateRequest
	require.NoError(t, json.Unmarshal([]byte((*bodies)[1]), &afterReq))
	require.Equal(t, models.AfterSimulateRequest{
		TestSetID:    "test-set-3",
		TestCaseName: "get-check-time-3",
		SendLagNS:    (975800 * time.Microsecond).Nanoseconds(),
	}, afterReq)
}

func TestAgentClient_BeforeSimulateReanchorWireContract(t *testing.T) {
	at := time.Date(2026, 12, 8, 16, 10, 21, 667482000, time.UTC)

	cases := []struct {
		name           string
		status         int
		body           string
		wantReanchored bool
		wantErr        bool
	}{
		{name: "applied_true", status: http.StatusOK, body: `{"reanchored":true}`, wantReanchored: true},
		{name: "refused_false", status: http.StatusOK, body: `{"reanchored":false}`, wantReanchored: false},
		{name: "bare_200_empty_fails_closed", status: http.StatusOK, body: ``, wantReanchored: false},
		{name: "empty_json_object_200_fails_closed", status: http.StatusOK, body: `{}`, wantReanchored: false},
		{name: "malformed_json_200_fails_closed", status: http.StatusOK, body: `not-json`, wantReanchored: false},
		{name: "status_204_refused", status: http.StatusNoContent, body: ``, wantReanchored: false},
		{name: "status_500_error", status: http.StatusInternalServerError, body: `boom`, wantReanchored: false, wantErr: true},
		{name: "status_501_error", status: http.StatusNotImplemented, body: `unsupported`, wantReanchored: false, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				if tc.body != "" {
					_, _ = w.Write([]byte(tc.body))
				}
			}))
			defer srv.Close()

			cfg := config.New()
			cfg.Agent.AgentURI = srv.URL
			cli := New(zap.NewNop(), nil, cfg)
			got, err := cli.BeforeSimulateReanchor(context.Background(), &at, "test-set-3", "get-check-time-3")
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantReanchored, got)
		})
	}
}
