package routes

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

func TestStoreMocksAdmission_RefusalReturns422AndPreservesPriorCorpus(t *testing.T) {
	t.Cleanup(func() { coreAgent.RegisterMockAdmission(nil) })

	cases := []struct {
		name     string
		errFn    func(m *models.Mock) error
		wantMock string
		wantCode string
		wantText string
	}{
		{
			name: "structured MockAdmissionError key absent",
			errFn: func(m *models.Mock) error {
				if m.Name == "bad-mock" {
					return &coreAgent.MockAdmissionError{
						Code: "redaction_key_absent",
						Err:  errors.New("mock bad-mock needs key k-1 which was not pushed to this agent"),
					}
				}
				return nil
			},
			wantMock: "bad-mock",
			wantCode: "redaction_key_absent",
			wantText: "mock bad-mock needs key k-1 which was not pushed to this agent",
		},
		{
			name: "structured MockAdmissionError stamp unreadable",
			errFn: func(m *models.Mock) error {
				if m.Name == "bad-mock" {
					return &coreAgent.MockAdmissionError{
						Code: "redaction_stamp_unreadable",
						Err:  errors.New("mock bad-mock has an unreadable redaction stamp"),
					}
				}
				return nil
			},
			wantMock: "bad-mock",
			wantCode: "redaction_stamp_unreadable",
			wantText: "mock bad-mock has an unreadable redaction stamp",
		},
		{
			name: "structured MockAdmissionError legacy refused",
			errFn: func(m *models.Mock) error {
				if m.Name == "bad-mock" {
					return &coreAgent.MockAdmissionError{
						Mock: m.Name,
						Code: "redaction_legacy_refused",
						Err:  errors.New("mock bad-mock holds legacy redactions which this run refuses"),
					}
				}
				return nil
			},
			wantMock: "bad-mock",
			wantCode: "redaction_legacy_refused",
			wantText: "mock bad-mock holds legacy redactions which this run refuses",
		},
		{
			name: "plain error wraps ErrMockRefused with mock name",
			errFn: func(m *models.Mock) error {
				if m.Name == "bad-mock" {
					return errors.New("plain admission refusal")
				}
				return nil
			},
			wantMock: "bad-mock",
			wantCode: "",
			wantText: "plain admission refusal",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ag := agent.New(zap.NewNop(), nil, nil, nil, nil, config.New())
			r := chi.NewRouter()
			DefaultRoutes{}.New(r, ag, zap.NewNop())

			// Seed an initial valid corpus so we can prove a refused upload does
			// not overwrite or commit over what the agent already holds.
			coreAgent.RegisterMockAdmission(nil)
			seedMocks := []*models.Mock{{Name: "seed-1", Kind: models.HTTP}, {Name: "seed-2", Kind: models.HTTP}}
			require.NoError(t, ag.StoreMocks(context.Background(), seedMocks, nil))
			beforeStats, err := ag.MockStats(context.Background())
			require.NoError(t, err)
			require.Equal(t, 2, beforeStats.Loaded)

			coreAgent.RegisterMockAdmission(tc.errFn)

			// 1. Batched route: /agent/storemocks/batch returns 422 JSON and never commits.
			beginBody, _ := json.Marshal(models.StoreMocksBeginReq{FilteredCount: 2})
			bRec := httptest.NewRecorder()
			r.ServeHTTP(bRec, httptest.NewRequest(http.MethodPost, "/agent/storemocks/begin", bytes.NewReader(beginBody)))
			require.Equal(t, http.StatusOK, bRec.Code)
			var bResp models.StoreMocksBeginResp
			require.NoError(t, json.Unmarshal(bRec.Body.Bytes(), &bResp))

			batchRec := httptest.NewRecorder()
			r.ServeHTTP(batchRec, httptest.NewRequest(
				http.MethodPost,
				"/agent/storemocks/batch?id="+bResp.StagingID+"&seq=0",
				encodeBatchBody(t, 0, []string{"good-mock", "bad-mock"}, false),
			))
			require.Equal(t, http.StatusUnprocessableEntity, batchRec.Code)
			require.Contains(t, batchRec.Header().Get("Content-Type"), "application/json")
			var gotBatch map[string]string
			require.NoError(t, json.Unmarshal(batchRec.Body.Bytes(), &gotBatch))
			require.Equal(t, tc.wantMock, gotBatch["mock"])
			require.Equal(t, tc.wantCode, gotBatch["code"])
			require.Equal(t, tc.wantText, gotBatch["error"])

			// Attempting to commit the refused stage must fail as incomplete (409).
			comRec := httptest.NewRecorder()
			r.ServeHTTP(comRec, httptest.NewRequest(http.MethodPost, "/agent/storemocks/commit?id="+bResp.StagingID, nil))
			require.Equal(t, http.StatusConflict, comRec.Code)

			afterBatchStats, err := ag.MockStats(context.Background())
			require.NoError(t, err)
			require.Equal(t, 2, afterBatchStats.Loaded, "refused batched upload must leave prior corpus intact")

			// 2. Single-shot stream route: /agent/storemocks returns 422 JSON and preserves prior corpus.
			var streamBuf bytes.Buffer
			enc := gob.NewEncoder(&streamBuf)
			require.NoError(t, enc.Encode(models.MockStreamHeader{FilteredCount: 2}))
			require.NoError(t, enc.Encode(&models.Mock{Name: "good-mock", Kind: models.HTTP}))
			require.NoError(t, enc.Encode(&models.Mock{Name: "bad-mock", Kind: models.HTTP}))

			streamRec := httptest.NewRecorder()
			streamReq := httptest.NewRequest(http.MethodPost, "/agent/storemocks", &streamBuf)
			streamReq.Header.Set("Content-Type", models.StoreMocksStreamContentType)
			r.ServeHTTP(streamRec, streamReq)
			require.Equal(t, http.StatusUnprocessableEntity, streamRec.Code)
			require.Contains(t, streamRec.Header().Get("Content-Type"), "application/json")
			var gotStream map[string]string
			require.NoError(t, json.Unmarshal(streamRec.Body.Bytes(), &gotStream))
			require.Equal(t, tc.wantMock, gotStream["mock"])
			require.Equal(t, tc.wantCode, gotStream["code"])
			require.Equal(t, tc.wantText, gotStream["error"])

			afterStreamStats, err := ag.MockStats(context.Background())
			require.NoError(t, err)
			require.Equal(t, 2, afterStreamStats.Loaded, "refused stream upload must leave prior corpus intact")

			// 3. Direct in-process StoreMocks also enforces admission and wraps ErrMockRefused.
			directErr := ag.StoreMocks(context.Background(), []*models.Mock{{Name: "bad-mock", Kind: models.HTTP}}, nil)
			require.Error(t, directErr)
			require.True(t, errors.Is(directErr, coreAgent.ErrMockRefused))
			afterDirectStats, err := ag.MockStats(context.Background())
			require.NoError(t, err)
			require.Equal(t, 2, afterDirectStats.Loaded)
		})
	}
}
