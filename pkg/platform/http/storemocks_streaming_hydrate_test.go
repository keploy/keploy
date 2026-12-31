package http_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type peakTrackingPayloadSource struct {
	mu            sync.Mutex
	docs          map[string]*models.Mock
	mutate        models.PayloadMutator
	batchMut      models.BatchPayloadMutator
	maxBatchMocks int
	maxBatchBytes int
	loadCalls     atomic.Int64
	batchCalls    atomic.Int64
}

func (s *peakTrackingPayloadSource) LoadPayload(_ context.Context, at models.PayloadAt) (*models.Mock, error) {
	s.loadCalls.Add(1)
	s.mu.Lock()
	if 1 > s.maxBatchMocks {
		s.maxBatchMocks = 1
	}
	if at.Length > s.maxBatchBytes {
		s.maxBatchBytes = at.Length
	}
	m := s.docs[at.Name]
	s.mu.Unlock()
	if m == nil {
		return nil, fmt.Errorf("missing mock %q", at.Name)
	}
	return m.ShallowCopy(), nil
}

func (s *peakTrackingPayloadSource) LoadPayloadBatch(_ context.Context, ats []models.PayloadAt) ([]*models.Mock, error) {
	s.batchCalls.Add(1)
	totalBytes := 0
	for _, at := range ats {
		totalBytes += at.Length
	}
	s.mu.Lock()
	if len(ats) > s.maxBatchMocks {
		s.maxBatchMocks = len(ats)
	}
	if totalBytes > s.maxBatchBytes {
		s.maxBatchBytes = totalBytes
	}
	out := make([]*models.Mock, len(ats))
	for i, at := range ats {
		m := s.docs[at.Name]
		if m == nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("missing mock %q", at.Name)
		}
		out[i] = m.ShallowCopy()
	}
	s.mu.Unlock()
	return out, nil
}

func (s *peakTrackingPayloadSource) SetPayloadMutator(m models.PayloadMutator) { s.mutate = m }
func (s *peakTrackingPayloadSource) PayloadMutator() models.PayloadMutator     { return s.mutate }
func (s *peakTrackingPayloadSource) SetBatchPayloadMutator(m models.BatchPayloadMutator) {
	s.batchMut = m
}
func (s *peakTrackingPayloadSource) BatchPayloadMutator() models.BatchPayloadMutator {
	return s.batchMut
}

func TestStoreMocksBatchedStreamingHydrationPeakBounded(t *testing.T) {
	ctx := context.Background()
	const (
		numMocks = 350
		docBytes = 20 << 10 // 20 KiB each => ~7 MiB total (fits in 1 batched-v1 8 MiB HTTP batch)
	)
	body := strings.Repeat("a", docBytes-512)
	base := time.Unix(1700000000, 0).UTC()

	for _, withBatchMutator := range []bool{false, true} {
		name := "without_batch_mutator"
		if withBatchMutator {
			name = "with_batch_mutator"
		}
		t.Run(name, func(t *testing.T) {
			src := &peakTrackingPayloadSource{docs: make(map[string]*models.Mock, numMocks)}
			var batchMutatedMocks atomic.Int64
			if withBatchMutator {
				src.SetBatchPayloadMutator(func(_ context.Context, ms []*models.Mock) error {
					batchMutatedMocks.Add(int64(len(ms)))
					return nil
				})
			}

			stubs := make([]*models.Mock, 0, numMocks)
			for i := 0; i < numMocks; i++ {
				mName := fmt.Sprintf("mock-stream-%04d", i)
				full := &models.Mock{
					Version: models.GetVersion(),
					Name:    mName,
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks"},
						ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
						ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
						HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc.local/items/%d", i)},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					},
				}
				src.docs[mName] = full
				stub := full.ShallowCopy()
				stub.LeavePayloadOnDisk(src, models.PayloadAt{Offset: int64(i * docBytes), Length: docBytes, Name: mName})
				stubs = append(stubs, stub)
			}

			cfg := config.New()
			cfg.Test.StrictMockWindow = true
			ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
			r := chi.NewRouter()
			routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
			srv := httptest.NewServer(r)
			defer srv.Close()

			client := newClient(t, srv.URL+"/agent")
			if err := client.StoreMocks(ctx, stubs, nil); err != nil {
				t.Fatalf("StoreMocks: %v", err)
			}
			if got := readAgentLoadedMocks(t, srv.URL); got != numMocks {
				t.Fatalf("agent loaded %d mocks, want %d", got, numMocks)
			}
			if withBatchMutator && batchMutatedMocks.Load() != numMocks {
				t.Fatalf("BatchPayloadMutator saw %d mocks, want %d", batchMutatedMocks.Load(), numMocks)
			}
			const maxAllowedHydrateBytes = 1280 << 10 // 1.25 MiB cap vs 7 MiB full batch
			if src.maxBatchBytes > maxAllowedHydrateBytes {
				t.Fatalf("peak hydrated sub-batch = %d bytes (%d mocks), want <= %d bytes (must stream-hydrate inside batched-v1 frame)",
					src.maxBatchBytes, src.maxBatchMocks, maxAllowedHydrateBytes)
			}
		})
	}
}
