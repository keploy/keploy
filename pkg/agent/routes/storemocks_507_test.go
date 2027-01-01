package routes

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type errStoreMocksSvc struct {
	agent.Service
	streamErr error
	batchErr  error
	commitErr error
}

func (s *errStoreMocksSvc) StoreMocksStream(_ context.Context, _ models.MockStreamHeader, _ *gob.Decoder) error {
	return s.streamErr
}

func (s *errStoreMocksSvc) BeginStoreMocks(_ context.Context, _ models.StoreMocksBeginReq) (string, error) {
	return "stg-507", nil
}

func (s *errStoreMocksSvc) StoreMocksBatch(_ context.Context, _ string, _ int, _ models.MockBatchHeader, _ *gob.Decoder) (models.StoreMocksBatchResp, error) {
	return models.StoreMocksBatchResp{}, s.batchErr
}

func (s *errStoreMocksSvc) CommitStoreMocks(_ context.Context, _ string) error {
	return s.commitErr
}

func (s *errStoreMocksSvc) AbortStoreMocks(_ context.Context, _ string) error {
	return nil
}

func TestStoreMocksRoutes_HTTP507ForSpillBudgetAndENOSPC(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{
			name:       "ErrStoreMocksSpillBudgetExceeded returns 507",
			err:        fmt.Errorf("ingest failed: %w", agent.ErrStoreMocksSpillBudgetExceeded),
			wantStatus: http.StatusInsufficientStorage,
		},
		{
			name:       "wrapped syscall.ENOSPC returns 507",
			err:        fmt.Errorf("disk write: %w", syscall.ENOSPC),
			wantStatus: http.StatusInsufficientStorage,
		},
		{
			name:       "unrelated internal error returns 500",
			err:        errors.New("unexpected internal failure"),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &errStoreMocksSvc{
				streamErr: tc.err,
				batchErr:  tc.err,
				commitErr: tc.err,
			}
			r := chi.NewRouter()
			DefaultRoutes{}.New(r, svc, zap.NewNop())

			// 1. Legacy stream: POST /agent/storemocks
			var streamBuf bytes.Buffer
			mockStream(t, &streamBuf, []string{"m1"})
			sReq := httptest.NewRequest(http.MethodPost, "/agent/storemocks", &streamBuf)
			sReq.Header.Set("Content-Type", models.StoreMocksStreamContentType)
			sRec := httptest.NewRecorder()
			r.ServeHTTP(sRec, sReq)
			require.Equal(t, tc.wantStatus, sRec.Code, "POST /agent/storemocks status")
			var streamResp models.AgentResp
			require.NoError(t, gob.NewDecoder(sRec.Body).Decode(&streamResp))
			require.False(t, streamResp.IsSuccess)
			require.Contains(t, streamResp.ErrorMsg, tc.err.Error())

			// 2. Batched ingest: POST /agent/storemocks/batch
			bReq := httptest.NewRequest(http.MethodPost, "/agent/storemocks/batch?id=stg-507&seq=0", encodeBatchBody(t, 0, []string{"m1"}, false))
			bReq.Header.Set("Content-Type", models.StoreMocksStreamContentType)
			bRec := httptest.NewRecorder()
			r.ServeHTTP(bRec, bReq)
			require.Equal(t, tc.wantStatus, bRec.Code, "POST /agent/storemocks/batch status")
			var batchResp models.StoreMocksBatchResp
			require.NoError(t, json.Unmarshal(bRec.Body.Bytes(), &batchResp))
			require.False(t, batchResp.IsSuccess)
			require.Contains(t, batchResp.ErrorMsg, tc.err.Error())

			// 3. Batched commit: POST /agent/storemocks/commit
			cReq := httptest.NewRequest(http.MethodPost, "/agent/storemocks/commit?id=stg-507", nil)
			cRec := httptest.NewRecorder()
			r.ServeHTTP(cRec, cReq)
			require.Equal(t, tc.wantStatus, cRec.Code, "POST /agent/storemocks/commit status")
			var commitResp models.AgentResp
			require.NoError(t, json.Unmarshal(cRec.Body.Bytes(), &commitResp))
			require.False(t, commitResp.IsSuccess)
			require.Contains(t, commitResp.ErrorMsg, tc.err.Error())
		})
	}
}
