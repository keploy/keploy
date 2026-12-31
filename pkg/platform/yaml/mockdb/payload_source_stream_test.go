package mockdb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestPayloadSourceStreamPayloadsSingleOpenAndBoundedChunks(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	ys := New(zap.NewNop(), tmp, "mocks")

	const count = 40
	base := time.Unix(1700000000, 0).UTC()
	body := strings.Repeat("x", 8<<10) // ~8 KiB per mock => ~320 KiB total
	for i := 0; i < count; i++ {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("stream-mock-%03d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc.local/r/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
			},
		}
		if err := ys.InsertMock(ctx, m, "set-stream"); err != nil {
			t.Fatalf("InsertMock %d: %v", i, err)
		}
	}
	if err := ys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	idx, err := ys.IndexTestSetMocks(ctx, "set-stream", time.Time{}, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("IndexTestSetMocks: %v", err)
	}
	ps, ok := idx.Payloads.(*payloadSource)
	if !ok {
		t.Fatalf("Payloads = %T, want *payloadSource", idx.Payloads)
	}
	all := append(append([]*models.Mock(nil), idx.Filtered...), idx.Unfiltered...)
	if len(all) != count {
		t.Fatalf("indexed %d mocks, want %d", len(all), count)
	}

	// 1) Without BatchPayloadMutator: ForEachPayload uses StreamPayloads(0) => 1 open, 1 mock at a time.
	opensBefore := ps.openCount()
	var seenNames []string
	rb, err := models.ForEachPayload(ctx, all, 64<<10, func(i int, m *models.Mock) error {
		if m.Spec.HTTPResp == nil || len(m.Spec.HTTPResp.Body) != len(body) {
			return fmt.Errorf("mock %d body len = %d, want %d", i, len(m.Spec.HTTPResp.Body), len(body))
		}
		seenNames = append(seenNames, m.Name)
		return nil
	})
	if err != nil {
		t.Fatalf("ForEachPayload (no batch mutator): %v", err)
	}
	if rb != count || len(seenNames) != count {
		t.Fatalf("readBack=%d seen=%d, want %d", rb, len(seenNames), count)
	}
	if gotOpens := ps.openCount() - opensBefore; gotOpens != 1 {
		t.Fatalf("StreamPayloads(0) opens = %d, want 1", gotOpens)
	}

	// 2) With BatchPayloadMutator: StreamPayloads(64 KiB) => still 1 open, multiple <=64 KiB chunks.
	opensBefore = ps.openCount()
	var batchCalls, maxChunkLen int
	ps.SetBatchPayloadMutator(func(_ context.Context, chunk []*models.Mock) error {
		batchCalls++
		if len(chunk) > maxChunkLen {
			maxChunkLen = len(chunk)
		}
		return nil
	})
	rb, err = models.ForEachPayload(ctx, all, 64<<10, func(i int, m *models.Mock) error {
		if m.Name != seenNames[i] {
			return fmt.Errorf("mock %d name = %q, want %q", i, m.Name, seenNames[i])
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ForEachPayload (with batch mutator): %v", err)
	}
	if rb != count {
		t.Fatalf("readBack = %d, want %d", rb, count)
	}
	if gotOpens := ps.openCount() - opensBefore; gotOpens != 1 {
		t.Fatalf("StreamPayloads(64KiB) opens = %d, want 1", gotOpens)
	}
	if batchCalls < 3 || maxChunkLen >= count {
		t.Fatalf("expected >=3 bounded chunks (<%d mocks each), got calls=%d maxChunkLen=%d", count, batchCalls, maxChunkLen)
	}

	// Sanity-check file replacement detection still fails closed.
	mockFile := filepath.Join(tmp, "set-stream", "mocks.yaml")
	if err := os.Remove(mockFile); err != nil {
		t.Fatalf("remove mocks.yaml: %v", err)
	}
	if _, err := models.ForEachPayload(ctx, all[:1], 64<<10, func(_ int, _ *models.Mock) error { return nil }); err == nil {
		t.Fatalf("expected ErrPayloadFileReplaced after removing mocks.yaml, got nil")
	}
}
