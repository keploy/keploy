package agent

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
)

func TestStoreMocksStream_LaxHTTPSpillsInPlaceAndHydrates(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	a := strictAgent(true)

	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	body := strings.Repeat(`{"items":[1,2,3,4],"ok":true}`, 2048) // ~58 KiB
	filtered := make([]*models.Mock, 16)
	for i := range filtered {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		filtered[i] = &models.Mock{
			Name: fmt.Sprintf("stream-http-%02d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/items/%d", i), ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf("%02d:%s", i, body)},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}

	raw := encodeStreamBody(t, filtered, nil)
	dec := gob.NewDecoder(bytes.NewReader(raw))
	var hdr models.MockStreamHeader
	require.NoError(t, dec.Decode(&hdr))
	require.NoError(t, a.StoreMocksStream(context.Background(), hdr, dec))

	storedIface, ok := a.clientMocks.Load(uint64(0))
	require.True(t, ok)
	storage := storedIface.(*ClientMockStorage)
	defer func() {
		if storage.diskMocks != nil {
			_ = storage.diskMocks.Close()
		}
	}()

	require.NotNil(t, storage.diskMocks)
	require.Equal(t, 16, storage.diskMocks.SpilledResponses(),
		"all 16 lax-mode HTTP filtered mocks must spill responses in place")
	require.Len(t, storage.filtered, 16)

	for i, m := range storage.filtered {
		require.Nil(t, m.Spec.HTTPResp, "stored mock %d must remain parked without resident HTTPResp", i)
		require.True(t, m.HasSpilledResponse())
		cp := m.ShallowCopy()
		require.NoError(t, cp.HydrateResponse())
		require.NotNil(t, cp.Spec.HTTPResp)
		require.Equal(t, fmt.Sprintf("%02d:%s", i, body), cp.Spec.HTTPResp.Body)
		require.Nil(t, m.Spec.HTTPResp, "hydrating copy must not mutate stored mock")
	}
}

func TestStoreMocksStream_UnwritableTmpOverBudgetFailsFast(t *testing.T) {
	roDir := filepath.Join(t.TempDir(), "ro")
	require.NoError(t, os.MkdirAll(roDir, 0o555))
	defer func() { _ = os.Chmod(roDir, 0o755) }()
	t.Setenv("TMPDIR", roDir)
	// Force a small explicit memory budget (32 MiB) via env so the test runs
	// quickly without allocating hundreds of megabytes.
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "32MiB")

	a := strictAgent(true)
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	body := strings.Repeat("Z", 128*1024)
	filtered := make([]*models.Mock, 320) // ~40 MiB > 32 MiB budget
	for i := range filtered {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		filtered[i] = &models.Mock{
			Name: fmt.Sprintf("failfast-%03d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/big"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}

	raw := encodeStreamBody(t, filtered, nil)
	dec := gob.NewDecoder(bytes.NewReader(raw))
	var hdr models.MockStreamHeader
	require.NoError(t, dec.Decode(&hdr))

	err := a.StoreMocksStream(context.Background(), hdr, dec)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
		"expected ErrStoreMocksSpillBudgetExceeded, got: %v", err)
}
