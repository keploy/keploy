package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildF2StageMocks(t *testing.T, nHTTP int, httpBodySize int, includeHTTP2 bool) ([]*models.Mock, []models.MockEntry, []string, []models.TestWindow) {
	t.Helper()
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(12 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(20 * time.Second), End: t0.Add(22 * time.Second)},
	}
	payload := strings.Repeat("x", httpBodySize)
	all := make([]*models.Mock, 0, nHTTP+3)
	worker := make([]models.MockEntry, 0, nHTTP+2)
	bgNames := make([]string, 0, nHTTP+2)

	// One own test mock for test-1.
	own := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "own-test-1",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "Http"},
			ReqTimestampMock: t0.Add(11 * time.Second),
			ResTimestampMock: t0.Add(11*time.Second + time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/own/1"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "own-1"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}
	all = append(all, own)

	for i := 0; i < nHTTP; i++ {
		name := fmt.Sprintf("http-gap-%04d", i)
		at := t0.Add(25*time.Second + time.Duration(i)*time.Millisecond)
		mk := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "Http"},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/gap/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: payload},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: false},
		}
		all = append(all, mk)
		worker = append(worker, models.MockEntry{Name: name, Kind: string(models.HTTP), Place: "test-2", Optional: true})
		bgNames = append(bgNames, name)
	}

	if includeHTTP2 {
		at := t0.Add(30 * time.Second)
		h2 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP2,
			Name:    "http2-gap-login",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "Http2"},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTP2Req: &models.HTTP2Req{
					Method: models.Method("PUT"),
					URL:    "/v1/auth/kubernetes/login",
					Body:   `{"jwt":"tok"}`,
				},
				HTTP2Resp: &models.HTTP2Resp{
					StatusCode: 200,
					Body:       `{"auth":{"client_token":"s.123"}}`,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: false},
		}
		all = append(all, h2)
		worker = append(worker, models.MockEntry{Name: h2.Name, Kind: string(models.HTTP2), Place: "test-2", Optional: true})
		bgNames = append(bgNames, h2.Name)
	}

	return all, worker, bgNames, windows
}

type f2PoolWindowProxy struct {
	*servingProxy
}

func (p *f2PoolWindowProxy) SetExactPoolWindow(w *proxyPkg.ExactPoolWindow) error {
	p.mm.SetExactPoolWindow(w)
	return nil
}

func (p *f2PoolWindowProxy) SetExplicitWorkerStartupMocks(names []string) {
	p.mm.SetExplicitWorkerStartupMocks(names)
}

// TestExactStaging_OptionalBackgroundCutPreservesNonKeyPagedKindsAndInMemorySets
// proves that capping optional gap mocks in MockManager.background applies only
// when ExactPoolWindow is active and only to key-paged kinds, leaving HTTP/2
// (and any non-opted-in kind), in-memory sets, and SetExplicitWorkerStartupMocks
// complete.
func TestExactStaging_OptionalBackgroundCutPreservesNonKeyPagedKindsAndInMemorySets(t *testing.T) {
	ctx := context.Background()

	t.Run("disk_window_keeps_http2_optional_gap_and_explicit_set", func(t *testing.T) {
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &f2PoolWindowProxy{servingProxy: newServingProxy()}
		a.Proxy = p

		// 6,000 HTTP mocks (byCount = 6,000 * 3072 = ~18.4 MiB > 16 MiB trigger) + 1 HTTP/2 gap mock
		// plus 1 pinned/keyless HTTP/1.1 gap mock (learns URL path, so window key extractor pins it).
		all, worker, bgNames, windows := buildF2StageMocks(t, 6000, 64, true)
		pinnedHTTP := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "http-gap-pinned-learned-url",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "Http"},
				ReqTimestampMock: windows[1].End.Add(9 * time.Second),
				ResTimestampMock: windows[1].End.Add(9*time.Second + time.Millisecond),
				ReqBodyNoise:     map[string][]string{"url.path": {"1"}},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/tenant/t-99/status"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: false},
		}
		all = append(all, pinnedHTTP)
		worker = append(worker, models.MockEntry{Name: pinnedHTTP.Name, Kind: string(models.HTTP), Place: "test-2", Optional: true})
		bgNames = append(bgNames, pinnedHTTP.Name)
		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, mk := range all {
			require.NoError(t, disk.Add(mk))
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()
		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[len(windows)-1].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			StrictMockWindow:       true,
			BackgroundMocks:        bgNames,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage:  true,
				Pool:   nil,
				Worker: worker,
				Order:  []string{"test-1", "test-2"},
			},
		}
		require.NoError(t, a.UpdateMockParams(ctx, params))
		require.NotNil(t, p.mm.ActiveExactPoolWindow(), "precondition: 22 MiB HTTP set must activate ExactPoolWindow")

		// HTTP/2 is NOT key-paged on ExactPoolWindow: its optional gap mock MUST
		// remain in MockManager.background so backgroundServeOrMiss serves 200.
		call := p.mm.MarkCallRound()
		h2Recs := integrations.BackgroundRecordingsAt(p.mm, call, models.HTTP2)
		foundH2 := false
		for _, rec := range h2Recs {
			if rec.Mock != nil && rec.Mock.Name == "http2-gap-login" {
				foundH2 = true
			}
		}
		require.True(t, foundH2, "HTTP/2 optional gap recording must stay in BackgroundRecordingsAt when ExactPoolWindow is active")

		// Explicit worker/startup set must stay uncut for both HTTP/2 and HTTP.
		require.True(t, p.mm.IsExplicitWorkerOrStartup("http2-gap-login"))
		require.True(t, p.mm.IsExplicitWorkerOrStartup("http-gap-5999"))

		// Resident HTTP BackgroundRecordingsAt must stay bounded (not all 6,000 decoded),
		// while pinned/keyless HTTP gap mocks (which lack window keys) MUST remain resident.
		httpRecs := integrations.BackgroundRecordingsAt(p.mm, call, models.HTTP)
		require.LessOrEqual(t, len(httpRecs), unfilteredResidentLimit, "key-paged HTTP optional gap mocks should stay bounded in MockManager.background")
		foundPinnedHTTP := false
		for _, rec := range httpRecs {
			if rec.Mock != nil && rec.Mock.Name == "http-gap-pinned-learned-url" {
				foundPinnedHTTP = true
			}
		}
		require.True(t, foundPinnedHTTP, "pinned/keyless HTTP optional gap recording must stay in BackgroundRecordingsAt when ExactPoolWindow is active")
	})

	t.Run("in_memory_set_never_cuts_optional_background_above_1024", func(t *testing.T) {
		a, _ := wireAgent(t, models.MODE_TEST)
		p := newServingProxy()
		a.Proxy = p

		// 1,100 tiny HTTP mocks (~1 MiB < 16 MiB trigger) + 1 HTTP/2 gap mock:
		// stays in memory (ExactPoolWindow is nil), so NO background mocks may be cut.
		all, worker, bgNames, windows := buildF2StageMocks(t, 1100, 64, true)
		require.NoError(t, a.StoreMocks(ctx, all, nil))

		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[len(windows)-1].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			BackgroundMocks:        bgNames,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage:  true,
				Pool:   nil,
				Worker: worker,
			},
		}
		require.NoError(t, a.UpdateMockParams(ctx, params))
		require.Nil(t, p.mm.ActiveExactPoolWindow(), "precondition: <16 MiB set stays in memory")

		call := p.mm.MarkCallRound()
		h2Recs := integrations.BackgroundRecordingsAt(p.mm, call, models.HTTP2)
		require.Len(t, h2Recs, 1, "HTTP/2 gap recording must stay in BackgroundRecordingsAt on in-memory set")
		httpRecs := integrations.BackgroundRecordingsAt(p.mm, call, models.HTTP)
		require.Len(t, httpRecs, 1100, "all 1,100 HTTP gap recordings must stay in BackgroundRecordingsAt when ExactPoolWindow is inactive")
	})
}

var _ = proxyPkg.ExactPoolKeyPagedKind
var _ = zap.NewNop
