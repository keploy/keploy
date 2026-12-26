package agent

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/containerkey"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func encodeBatchMocks(t *testing.T, mocks []*models.Mock) *gob.Decoder {
	t.Helper()
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	for _, m := range mocks {
		require.NoError(t, enc.Encode(m))
	}
	return gob.NewDecoder(&buf)
}

func TestStoreMocksStream_LaxHTTPSpillsInPlaceAndHydrates(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	body := strings.Repeat(`{"items":[1,2,3,4],"ok":true}`, 2048) // ~58 KiB
	makeLegacyHTTPMocks := func(n int) []*models.Mock {
		filtered := make([]*models.Mock, n)
		for i := range filtered {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			filtered[i] = &models.Mock{
				Name: fmt.Sprintf("stream-http-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					// Legacy pre-v3.6.128 recording without stated lifetime (LifetimeSession -> EligibleForDisk=false).
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/items/%d", i), ProtoMajor: 1, ProtoMinor: 1},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf("%02d:%s", i, body)},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}
		return filtered
	}

	t.Run("shipped strict mode on unbounded host keeps legacy HTTP answers in RAM", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "")
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
		prevLimit := debug.SetMemoryLimit(-1)
		debug.SetMemoryLimit(1<<63 - 1)
		t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })

		a := strictAgent(true)
		filtered := makeLegacyHTTPMocks(16)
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

		require.Equal(t, 0, storage.diskMocks.SpilledResponses(),
			"shipped strict mode must NOT eagerly park legacy session HTTP answers on an unbounded host")
		require.Len(t, storage.filtered, 16)
		for i, m := range storage.filtered {
			require.NotNil(t, m.Spec.HTTPResp, "legacy mock %d must remain resident on unbounded host", i)
			require.False(t, m.HasSpilledResponse())
		}
	})

	t.Run("shipped strict mode with explicit budget parks legacy HTTP answers and hydrates cleanly", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "512KiB") // trigger = 256 KiB < 16*58 KiB
		a := strictAgent(true)
		filtered := makeLegacyHTTPMocks(16)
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
			"all 16 legacy HTTP mocks must spill once trigger passes under explicit budget")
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
	})
}

func TestStoreMocksStream_UnwritableTmpOverBudgetFailsFast(t *testing.T) {
	// Point TMPDIR at a regular file so os.CreateTemp fails with ENOTDIR even
	// when tests run as root (CAP_DAC_OVERRIDE bypasses 0555 dir perms).
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("file"), 0o644))
	t.Setenv("TMPDIR", notADir)
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(32<<20))
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")

	t.Run("HTTP corpus fails fast", func(t *testing.T) {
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
	})

	t.Run("Generic/Redis corpus also trips budget fail-fast", func(t *testing.T) {
		a := strictAgent(true)
		base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		payload := strings.Repeat("R", 128*1024)
		filtered := make([]*models.Mock, 320) // ~40 MiB > 32 MiB budget
		for i := range filtered {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			filtered[i] = &models.Mock{
				Name: fmt.Sprintf("redis-failfast-%03d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks"},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Data: payload}}},
					},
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
			"expected ErrStoreMocksSpillBudgetExceeded for generic corpus, got: %v", err)
	})
}

func TestStoreMocksBatch_LaxModeSpillCleanupTTLRefreshAndConcurrentReuse(t *testing.T) {
	t.Run("explicit lax mode (StrictMockWindow=false) lazily spills HTTP responses and closes on replacement", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("TMPDIR", tmpDir)
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "64KiB")

		a := strictAgent(false)
		body := strings.Repeat("L", 64*1024)
		ts := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		m := &models.Mock{
			Name: "lax-http-0",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/lax"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}

		id, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: 1})
		require.NoError(t, err)
		_, err = a.StoreMocksBatch(context.Background(), id, 0, models.MockBatchHeader{Seq: 0, Count: 1}, encodeBatchMocks(t, []*models.Mock{m}))
		require.NoError(t, err)
		require.NoError(t, a.CommitStoreMocks(context.Background(), id))

		storedIface, ok := a.clientMocks.Load(uint64(0))
		require.True(t, ok)
		st1 := storedIface.(*ClientMockStorage)
		require.NotNil(t, st1.diskMocks)
		require.Equal(t, 1, st1.diskMocks.SpilledResponses())
		require.Len(t, st1.filtered, 1)
		parked := st1.filtered[0]
		require.Nil(t, parked.Spec.HTTPResp)
		require.True(t, parked.HasSpilledResponse())

		// Simulate repeated multi-test filtering + concurrent serve-time hydration.
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fMocks, pMocks := pkg.FilterPerTestAndLaxPromotedWithWindowsNoDeepCopy(
					context.Background(), zap.NewNop(), st1.filtered,
					ts.Add(-time.Second), ts.Add(time.Second),
					false, time.Time{}, time.Time{}, false, nil, false,
				)
				all := append(fMocks, pMocks...)
				require.Len(t, all, 1)
				cp := all[0].ShallowCopy()
				require.NoError(t, cp.HydrateResponse())
				require.NotNil(t, cp.Spec.HTTPResp)
				require.Equal(t, body, cp.Spec.HTTPResp.Body)
			}()
		}
		wg.Wait()
		require.Nil(t, parked.Spec.HTTPResp, "repeated concurrent serving must keep stored mock unhydrated")
		require.True(t, parked.HasSpilledResponse())

		// Replacing committed storage with a new StoreMocks retires the old
		// DiskMocks until the next UpdateMockParams or graceful shutdown so
		// in-flight background serves on set 1 do not fail with "store closed".
		id2, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: 0})
		require.NoError(t, err)
		require.NoError(t, a.CommitStoreMocks(context.Background(), id2))
		require.NoError(t, parked.ShallowCopy().HydrateResponse(), "retired DiskMocks stays open until pool swap or shutdown")
		a.closeAllRetiredDisks()
		require.Error(t, parked.ShallowCopy().HydrateResponse(), "retired DiskMocks must be closed on shutdown")

		entries, err := os.ReadDir(tmpDir)
		require.NoError(t, err)
		require.Empty(t, entries, "no temp files should remain in TMPDIR")
	})

	t.Run("AbortStoreMocks and TTL expiry close DiskMocks and leave zero temp files", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("TMPDIR", tmpDir)
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "64KiB")

		a := strictAgent(true)
		a.stagingTTL = 250 * time.Millisecond
		body := strings.Repeat("A", 64*1024)
		ts := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		mk := func(name string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/a"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}

		// 1. Abort closes disk immediately.
		idAbort, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: 2})
		require.NoError(t, err)
		_, err = a.StoreMocksBatch(context.Background(), idAbort, 0, models.MockBatchHeader{Seq: 0, Count: 1}, encodeBatchMocks(t, []*models.Mock{mk("abort-0")}))
		require.NoError(t, err)
		stAbort, ok := a.lookupStage(idAbort)
		require.True(t, ok)
		spilledAbort := stAbort.storage.filtered[0]
		require.True(t, spilledAbort.HasSpilledResponse())
		require.NoError(t, a.AbortStoreMocks(context.Background(), idAbort))
		require.Error(t, spilledAbort.ShallowCopy().HydrateResponse(), "aborted stage DiskMocks must be closed")

		// 2. Slow multi-batch upload refreshes TTL on every batch and commits cleanly
		// even when total upload duration exceeds stagingTTL.
		idSlow, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: 5})
		require.NoError(t, err)
		for seq := 0; seq < 5; seq++ {
			time.Sleep(90 * time.Millisecond) // 5 * 90ms = 450ms > 250ms stagingTTL
			_, err = a.StoreMocksBatch(context.Background(), idSlow, seq, models.MockBatchHeader{Seq: seq, Count: 1}, encodeBatchMocks(t, []*models.Mock{mk(fmt.Sprintf("slow-%d", seq))}))
			require.NoError(t, err, "batch %d should refresh TTL and remain active", seq)
		}
		require.NoError(t, a.CommitStoreMocks(context.Background(), idSlow))

		// 3. Idle stage expires after TTL and closes its DiskMocks.
		idExpire, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: 2})
		require.NoError(t, err)
		_, err = a.StoreMocksBatch(context.Background(), idExpire, 0, models.MockBatchHeader{Seq: 0, Count: 1}, encodeBatchMocks(t, []*models.Mock{mk("expire-0")}))
		require.NoError(t, err)
		stExpire, ok := a.lookupStage(idExpire)
		require.True(t, ok)
		spilledExpire := stExpire.storage.filtered[0]

		require.Eventually(t, func() bool {
			_, stillThere := a.lookupStage(idExpire)
			return !stillThere
		}, time.Second, 15*time.Millisecond)
		require.Error(t, spilledExpire.ShallowCopy().HydrateResponse(), "expired stage DiskMocks must be closed")

		// Clean up committed storage from step 2.
		if storedIface, ok := a.clientMocks.Load(uint64(0)); ok {
			if st, _ := storedIface.(*ClientMockStorage); st != nil && st.diskMocks != nil {
				_ = st.diskMocks.Close()
			}
		}
		entries, err := os.ReadDir(tmpDir)
		require.NoError(t, err)
		require.Empty(t, entries, "no temp files should remain in TMPDIR after abort/expire/close")
	})
}

func TestStoreMocks_LaxModeUnwritableTmp115PctBudgetFailsFast(t *testing.T) {
	baseTmp := t.TempDir()
	notADir := filepath.Join(baseTmp, "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("file"), 0o644))
	writableDir := filepath.Join(baseTmp, "writable")
	require.NoError(t, os.MkdirAll(writableDir, 0o755))
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(1<<20))
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "1MiB")

	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	body := strings.Repeat("X", 64*1024)
	buildMocks := func() []*models.Mock {
		// 18 * 64 KiB = 1.125 MiB bodies + per-mock overhead (~1.15x 1 MiB budget).
		// Prior resident mocks kept before lazy spill triggers at 0.5x budget
		// must count toward diskFallbackBytes so total resident RAM never
		// overshoots 1.0x budget.
		mocks := make([]*models.Mock, 18)
		for i := range mocks {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("lax-115pct-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/lax"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}
		return mocks
	}

	t.Run("StoreMocksBatch", func(t *testing.T) {
		t.Setenv("TMPDIR", notADir)
		a := strictAgent(false)
		mocks := buildMocks()
		id, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: len(mocks)})
		require.NoError(t, err)
		_, err = a.StoreMocksBatch(context.Background(), id, 0, models.MockBatchHeader{Seq: 0, Count: len(mocks)}, encodeBatchMocks(t, mocks))
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
			"expected ErrStoreMocksSpillBudgetExceeded in lax batch mode, got: %v", err)
	})

	t.Run("StoreMocksStream", func(t *testing.T) {
		t.Setenv("TMPDIR", notADir)
		a := strictAgent(false)
		mocks := buildMocks()
		raw := encodeStreamBody(t, mocks, nil)
		dec := gob.NewDecoder(bytes.NewReader(raw))
		var hdr models.MockStreamHeader
		require.NoError(t, dec.Decode(&hdr))
		err := a.StoreMocksStream(context.Background(), hdr, dec)
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
			"expected ErrStoreMocksSpillBudgetExceeded in lax stream mode, got: %v", err)
	})

	t.Run("SpillResponseInPlace failure after lazy disk init still accounts for prior resident mocks", func(t *testing.T) {
		t.Setenv("TMPDIR", writableDir)
		a := strictAgent(false)
		// Mix 8 non-spillable GENERIC mocks (~520 KiB that stay resident even
		// after lazy disk init) + 1 HTTP mock that pushes laxResidentRespBytes
		// over half-budget (or 9 HTTP mocks for the retroactive-spill check):
		// verify BOTH that non-spillable prior resident bytes remain accounted
		// for after disk failure AND that spilled mocks do not leak budget.
		genericBlob := strings.Repeat("G", 64*1024)
		batch0 := make([]*models.Mock, 0, 17)
		for i := 0; i < 8; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			batch0 = append(batch0, &models.Mock{
				Name: fmt.Sprintf("lax-nonspill-%02d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks"},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Data: genericBlob}}},
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			})
		}
		httpMocks := buildMocks()
		// 9 HTTP mocks push laxResidentRespBytes > 512 KiB, triggering lazy disk
		// init and retroactively spilling all 9 HTTP mocks while the 8 GENERIC
		// mocks remain resident (~520 KiB).
		batch0 = append(batch0, httpMocks[:9]...)

		id, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: len(batch0) + 9})
		require.NoError(t, err)
		defer func() { _ = a.AbortStoreMocks(context.Background(), id) }()

		_, err = a.StoreMocksBatch(context.Background(), id, 0, models.MockBatchHeader{Seq: 0, Count: len(batch0)}, encodeBatchMocks(t, batch0))
		require.NoError(t, err)

		st, ok := a.lookupStage(id)
		require.True(t, ok)
		func() {
			st.mu.Lock()
			defer st.mu.Unlock()
			require.NotNil(t, st.disk, "lazy spill disk should be created once HTTP responses exceed budget/2")
			require.Greater(t, st.residentBytes, int64(512*1024), "prior 8 non-spillable resident mocks must remain tracked")
			require.Less(t, st.residentBytes, int64(700*1024), "retroactively spilled HTTP mocks must have freed their response bytes")
			// Simulate disk failure (e.g. ENOSPC / I/O error) on subsequent spills.
			require.NoError(t, st.disk.Close())
		}()

		// Remaining 9 HTTP mocks (~585 KiB) fail SpillResponseInPlace; combined
		// with the prior ~520 KiB resident non-spillable mocks, total resident
		// bytes exceed the 1 MiB budget immediately.
		_, err = a.StoreMocksBatch(context.Background(), id, 1, models.MockBatchHeader{Seq: 1, Count: 9}, encodeBatchMocks(t, httpMocks[9:]))
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
			"expected ErrStoreMocksSpillBudgetExceeded when SpillResponseInPlace fails after lazy init, got: %v", err)
	})
}

func TestStoreMocks_LaxModeUnfilteredNonSpillableAfterLazySpillFailFailsFast(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("file"), 0o644))
	t.Setenv("TMPDIR", notADir)
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(1<<20))
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "1MiB")

	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	httpBody := strings.Repeat("H", 64*1024)
	genBody := strings.Repeat("G", 64*1024)
	buildMocks := func() (filtered, unfiltered []*models.Mock) {
		// 9 filtered HTTP mocks (576 KiB > 512 KiB half-budget) trigger lazy
		// ensureSpillDisk which fails with diskInitErr != nil while
		// UnfilteredCount (10 <= 1024) leaves unfilteredDiskInitErr == nil.
		// Subsequent non-spillable unfiltered mocks push total resident bytes
		// past 1 MiB and must still be budget-checked against diskInitErr.
		filtered = make([]*models.Mock, 9)
		for i := range filtered {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			filtered[i] = &models.Mock{
				Name: fmt.Sprintf("lax-filt-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/f"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: httpBody},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}
		unfiltered = make([]*models.Mock, 10)
		for i := range unfiltered {
			ts := base.Add(time.Duration(100+i) * time.Millisecond)
			unfiltered[i] = &models.Mock{
				Name: fmt.Sprintf("lax-unfilt-gen-%02d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "config"},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Data: genBody}}},
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}
		return filtered, unfiltered
	}

	t.Run("StoreMocksBatch", func(t *testing.T) {
		a := strictAgent(false)
		filtered, unfiltered := buildMocks()
		all := append(append([]*models.Mock(nil), filtered...), unfiltered...)
		id, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{
			FilteredCount:   len(filtered),
			UnfilteredCount: len(unfiltered),
		})
		require.NoError(t, err)
		_, err = a.StoreMocksBatch(context.Background(), id, 0, models.MockBatchHeader{Seq: 0, Count: len(all)}, encodeBatchMocks(t, all))
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
			"expected ErrStoreMocksSpillBudgetExceeded on unfiltered non-spillable batch mocks, got: %v", err)
	})

	t.Run("StoreMocksStream", func(t *testing.T) {
		a := strictAgent(false)
		filtered, unfiltered := buildMocks()
		raw := encodeStreamBody(t, filtered, unfiltered)
		dec := gob.NewDecoder(bytes.NewReader(raw))
		var hdr models.MockStreamHeader
		require.NoError(t, dec.Decode(&hdr))
		err := a.StoreMocksStream(context.Background(), hdr, dec)
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
			"expected ErrStoreMocksSpillBudgetExceeded on unfiltered non-spillable stream mocks, got: %v", err)
	})
}

func TestStoreMocks_LargeMongoRequestsUnwritableTmpFailsFast(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("file"), 0o644))
	t.Setenv("TMPDIR", notADir)
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(8<<20))
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")

	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	bigInsert := `{"insert":"items","documents":[{"blob":"` + strings.Repeat("M", 256*1024) + `"}]}`
	buildMocks := func() []*models.Mock {
		// 48 * 256 KiB = 12 MiB MongoRequests with tiny {ok:1} responses > 8 MiB budget.
		mocks := make([]*models.Mock, 48)
		for i := range mocks {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("mongo-big-req-%02d", i),
				Kind: models.Mongo,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks"},
					MongoRequests: []models.MongoRequest{
						{
							Header:  &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{bigInsert}},
						},
					},
					MongoResponses: []models.MongoResponse{
						{
							Header:  &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{`{"ok":1}`}},
						},
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}
		return mocks
	}

	t.Run("StoreMocksBatch", func(t *testing.T) {
		a := strictAgent(true)
		mocks := buildMocks()
		id, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: len(mocks)})
		require.NoError(t, err)
		_, err = a.StoreMocksBatch(context.Background(), id, 0, models.MockBatchHeader{Seq: 0, Count: len(mocks)}, encodeBatchMocks(t, mocks))
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
			"expected ErrStoreMocksSpillBudgetExceeded for large MongoRequests batch, got: %v", err)
	})

	t.Run("StoreMocksStream", func(t *testing.T) {
		a := strictAgent(true)
		mocks := buildMocks()
		raw := encodeStreamBody(t, mocks, nil)
		dec := gob.NewDecoder(bytes.NewReader(raw))
		var hdr models.MockStreamHeader
		require.NoError(t, dec.Decode(&hdr))
		err := a.StoreMocksStream(context.Background(), hdr, dec)
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
			"expected ErrStoreMocksSpillBudgetExceeded for large MongoRequests stream, got: %v", err)
	})
}

func TestStoreMocks_HealthyTmpNonSpillableAndLargeRequestsOverBudgetFailsFast(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	blob := strings.Repeat("B", 64*1024)
	const count = 40 // ~2.5 MiB > 2 MiB budget

	cases := []struct {
		name  string
		build func() []*models.Mock
	}{
		{
			name: "PostgresV2",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("pg2-%02d", i),
						Kind: models.PostgresV2,
						Spec: models.MockSpec{
							Metadata:            map[string]string{"type": "mocks"},
							PostgresResponsesV2: []postgres.Response{{Payload: blob}},
							ReqTimestampMock:    ts,
							ResTimestampMock:    ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "PostgresV3",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("pg3-%02d", i),
						Kind: models.PostgresV3,
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "mocks"},
							PostgresV3: &models.PostgresV3Spec{
								Type: "query",
								Query: &models.PostgresV3QuerySpec{
									SQLNormalized: "SELECT payload FROM items",
									Response: &models.PostgresV3Response{
										Rows: []models.PostgresV3Cells{{{Value: blob}}},
									},
								},
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "MySQL",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("mysql-%02d", i),
						Kind: models.MySQL,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							MySQLResponses:   []mysql.Response{{Payload: blob}},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "Generic",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("generic-%02d", i),
						Kind: models.GENERIC,
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "mocks"},
							GenericResponses: []models.Payload{
								{Message: []models.OutputBinary{{Data: blob}}},
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "DNS",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("dns-%02d", i),
						Kind: models.DNS,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							DNSReq:           &models.DNSReq{Name: "svc.internal."},
							DNSResp:          &models.DNSResp{Answers: []string{blob}},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "HTTP2",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http2-%02d", i),
						Kind: models.HTTP2,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/v2/items", Authority: "svc"},
							HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: blob},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "ReadThroughHTTP",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					m := &models.Mock{
						Name: fmt.Sprintf("rt-http-%02d", i),
						Kind: models.HTTP,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/rt/%d", i), ProtoMajor: 1, ProtoMinor: 1},
							HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: blob},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
					require.True(t, models.MarkReadThrough(m))
					out[i] = m
				}
				return out
			},
		},
		{
			name: "LargeHTTPReq",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http-bigreq-%02d", i),
						Kind: models.HTTP,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							HTTPReq:          &models.HTTPReq{Method: "POST", URL: fmt.Sprintf("http://svc/upload/%d", i), Body: blob},
							HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: blob},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "LargeMongoRequests",
			build: func() []*models.Mock {
				reqSec := `{"insert":"items","blob":"` + blob + `"}`
				respSec := `{"ok":1,"blob":"` + blob + `"}`
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("mongo-bigreq-%02d", i),
						Kind: models.Mongo,
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "mocks"},
							MongoRequests: []models.MongoRequest{
								{Header: &models.MongoHeader{Opcode: 2013}, Message: &models.MongoOpMessage{Sections: []string{reqSec}}},
							},
							MongoResponses: []models.MongoResponse{
								{Header: &models.MongoHeader{Opcode: 2013}, Message: &models.MongoOpMessage{Sections: []string{respSec}}},
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
			t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(2<<20))
			t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "2MiB")

			t.Run("StoreMocksBatch", func(t *testing.T) {
				tmpDir := t.TempDir()
				t.Setenv("TMPDIR", tmpDir)
				a := strictAgent(false)
				mocks := tc.build()
				id, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: len(mocks)})
				require.NoError(t, err)
				_, err = a.StoreMocksBatch(context.Background(), id, 0, models.MockBatchHeader{Seq: 0, Count: len(mocks)}, encodeBatchMocks(t, mocks))
				require.Error(t, err)
				require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
					"healthy /tmp %s batch over budget must return ErrStoreMocksSpillBudgetExceeded, got: %v", tc.name, err)
				entries, readErr := os.ReadDir(tmpDir)
				require.NoError(t, readErr)
				require.Empty(t, entries, "failed batch must close and unlink any opened DiskMocks")
			})

			t.Run("StoreMocksStream", func(t *testing.T) {
				tmpDir := t.TempDir()
				t.Setenv("TMPDIR", tmpDir)
				a := strictAgent(false)
				mocks := tc.build()
				raw := encodeStreamBody(t, mocks, nil)
				dec := gob.NewDecoder(bytes.NewReader(raw))
				var hdr models.MockStreamHeader
				require.NoError(t, dec.Decode(&hdr))
				err := a.StoreMocksStream(context.Background(), hdr, dec)
				require.Error(t, err)
				require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
					"healthy /tmp %s stream over budget must return ErrStoreMocksSpillBudgetExceeded, got: %v", tc.name, err)
				entries, readErr := os.ReadDir(tmpDir)
				require.NoError(t, readErr)
				require.Empty(t, entries, "failed stream must close and unlink any opened DiskMocks")
			})

			t.Run("StoreMocksLegacy", func(t *testing.T) {
				a := strictAgent(false)
				mocks := tc.build()
				err := a.StoreMocks(context.Background(), mocks, nil)
				require.Error(t, err)
				require.True(t, errors.Is(err, ErrStoreMocksSpillBudgetExceeded),
					"healthy /tmp %s legacy StoreMocks over budget must return ErrStoreMocksSpillBudgetExceeded, got: %v", tc.name, err)
			})
		})
	}
}

func TestStoreMocks_LaxModeRetroactiveSpillFreesInitialHalfBudget(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	pad := strings.Repeat("R", 64*1024)
	buildMocks := func() []*models.Mock {
		// 40 * 64 KiB = 2.5 MiB on a 2 MiB budget in explicit lax mode:
		// mocks 0..15 stay buffered until mock 16 pushes laxResidentRespBytes
		// past budget/2 (1 MiB), at which point lazy ensureSpillDisk must
		// retroactively spill mocks 0..15 and subtract their spilled bytes from
		// residentBytes so all 40 mocks spill cleanly without tripping 507.
		out := make([]*models.Mock, 40)
		for i := range out {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			out[i] = &models.Mock{
				Name: fmt.Sprintf("retro-http-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/retro/%d", i), ProtoMajor: 1, ProtoMinor: 1},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf("%02d:%s", i, pad)},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}
		return out
	}

	verifyAllSpilledAndHydrate := func(t *testing.T, a *Agent) {
		t.Helper()
		storedIface, ok := a.clientMocks.Load(uint64(0))
		require.True(t, ok)
		st := storedIface.(*ClientMockStorage)
		t.Cleanup(func() {
			if st.diskMocks != nil {
				_ = st.diskMocks.Close()
			}
		})
		require.NotNil(t, st.diskMocks)
		require.Equal(t, 40, st.diskMocks.SpilledResponses(),
			"all 40 HTTP mocks (including the initial 16 before budget/2) must be retroactively spilled")
		require.Len(t, st.filtered, 40)
		for i, m := range st.filtered {
			require.Nil(t, m.Spec.HTTPResp, "mock %d must have nil HTTPResp after retroactive spill", i)
			require.True(t, m.HasSpilledResponse(), "mock %d must be marked spilled", i)
			cp := m.ShallowCopy()
			require.NoError(t, cp.HydrateResponse())
			require.NotNil(t, cp.Spec.HTTPResp)
			require.Equal(t, fmt.Sprintf("%02d:%s", i, pad), cp.Spec.HTTPResp.Body)
			require.Nil(t, m.Spec.HTTPResp)
		}
	}

	t.Run("StoreMocksBatch", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "2MiB")
		a := strictAgent(false)
		mocks := buildMocks()
		id, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: len(mocks)})
		require.NoError(t, err)
		_, err = a.StoreMocksBatch(context.Background(), id, 0, models.MockBatchHeader{Seq: 0, Count: len(mocks)}, encodeBatchMocks(t, mocks))
		require.NoError(t, err)
		require.NoError(t, a.CommitStoreMocks(context.Background(), id))
		verifyAllSpilledAndHydrate(t, a)
	})

	t.Run("StoreMocksStream", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "2MiB")
		a := strictAgent(false)
		mocks := buildMocks()
		raw := encodeStreamBody(t, mocks, nil)
		dec := gob.NewDecoder(bytes.NewReader(raw))
		var hdr models.MockStreamHeader
		require.NoError(t, dec.Decode(&hdr))
		require.NoError(t, a.StoreMocksStream(context.Background(), hdr, dec))
		verifyAllSpilledAndHydrate(t, a)
	})
}

// TestStoreMocks_UnlimitedHostNever507s verifies that on an unlimited host
// (no cgroup limit, no GOMEMLIMIT, no KEPLOY_MOCK_RESIDENT_BUDGET, where
// ResolveMockMemoryBudget falls back to its synthetic default-1GiB cache
// sizing with Bounded=false), hardResidentBudgetBytes returns 0 so resident
// mocks never trigger a spurious HTTP 507 where main succeeds, while bounded
// hosts enforce 507 with KEPLOY_MOCK_RESIDENT_BUDGET named in the error.
func TestStoreMocks_UnlimitedHostNever507s(t *testing.T) {
	unbounded := proxyPkg.MockMemoryBudget{
		BudgetBytes: 153 << 20,
		LimitBytes:  768 << 20,
		Source:      "default-1GiB(20%)",
		Bounded:     false,
	}
	require.Equal(t, int64(0), hardResidentBudgetBytes(unbounded),
		"unlimited host fallback must not impose a hard 507 ceiling")

	var resident int64
	big := &models.Mock{
		Name: "big-unbounded-mysql",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.TextResultSet{
						ColumnCount: 1,
						Rows: []*mysql.TextRow{{
							Values: []mysql.ColumnEntry{{Name: "v", Value: strings.Repeat("U", 64*1024)}},
						}},
					},
				},
			}},
		},
	}
	unboundedBudget := hardResidentBudgetBytes(unbounded)
	for i := 0; i < 3000; i++ { // ~192 MiB > old 153.6 MiB default-1GiB ceiling
		require.NoError(t, checkResidentMockBudget(&resident, &unboundedBudget, 0, big, nil))
	}
	require.Greater(t, resident, int64(160<<20))

	// GOMEMLIMIT without a container memory limit MUST never refuse with HTTP 507
	// because GOMEMLIMIT is a soft GC target and main replays with extra GC.
	goMemOnly := proxyPkg.MockMemoryBudget{
		BudgetBytes:     3 << 20,
		LimitBytes:      10 << 20,
		GoMemLimitBytes: 10 << 20,
		ContainerBytes:  0,
		Source:          "gomemlimit(30%)",
		Bounded:         true,
	}
	require.Equal(t, int64(0), hardResidentBudgetBytes(goMemOnly),
		"GOMEMLIMIT alone without a container limit must never impose a hard 507 ceiling")

	// Bounded container enforces max(90%, limit - 256 MiB) and names
	// KEPLOY_MEMORY_LIMIT_BYTES in the refusal error. Pin KEPLOY_MEMORY_LIMIT_BYTES
	// to the synthetic 10 MiB container so a larger host cgroup does not override
	// the live re-read right before 507 refusal.
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(10<<20))
	bounded := proxyPkg.MockMemoryBudget{
		BudgetBytes:    3 << 20,
		LimitBytes:     7 << 20,
		ContainerBytes: 10 << 20,
		Source:         "cgroup-v2(30%)",
		Bounded:        true,
	}
	wantOOMCeiling := (int64(10<<20) * 90) / 100
	require.Equal(t, wantOOMCeiling, hardResidentBudgetBytes(bounded))
	// 5 MiB of non-spillable MySQL mocks (> 3 MiB 30% cache budget, < 9 MiB 90% ceiling)
	// MUST pass (no regression vs main).
	var resMid int64
	midBudget := hardResidentBudgetBytes(bounded)
	for i := 0; i < 80; i++ {
		require.NoError(t, checkResidentMockBudget(&resMid, &midBudget, 0, big, nil))
	}
	// Exceeding the 90% OOM ceiling MUST fail fast with ErrStoreMocksSpillBudgetExceeded.
	var resBounded int64
	boundedBudget := hardResidentBudgetBytes(bounded)
	var bErr error
	for i := 0; i < 200; i++ {
		if err := checkResidentMockBudget(&resBounded, &boundedBudget, 0, big, nil); err != nil {
			bErr = err
			break
		}
	}
	require.ErrorIs(t, bErr, ErrStoreMocksSpillBudgetExceeded)
	require.Contains(t, bErr.Error(), "KEPLOY_MEMORY_LIMIT_BYTES")

	// Explicit KEPLOY_MOCK_RESIDENT_BUDGET keeps its old cache-only meaning:
	// it never imposes a hard 507 ceiling on an unbounded host and never lowers
	// the container ceiling on a bounded host.
	explicitUnbounded := proxyPkg.MockMemoryBudget{
		BudgetBytes: 2 << 20,
		LimitBytes:  10 << 20,
		Source:      "env-bytes(2MiB)",
		Bounded:     false,
		FromEnv:     true,
	}
	require.Equal(t, int64(0), hardResidentBudgetBytes(explicitUnbounded))
	explicitBounded := proxyPkg.MockMemoryBudget{
		BudgetBytes:    2 << 20,
		LimitBytes:     10 << 20,
		ContainerBytes: 10 << 20,
		HardLimitBytes: 9 << 20,
		Source:         "env-bytes(2MiB)",
		Bounded:        true,
		FromEnv:        true,
	}
	require.Equal(t, int64(9<<20), hardResidentBudgetBytes(explicitBounded))
}

func TestLoadPerTestMocks_EmptyDiskMocksSkipsDedupAndPreservesDuplicates(t *testing.T) {
	a := strictAgent(false)
	d, err := proxyPkg.NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	// Simulate lax-mode in-place spill: DiskMocks has inPlaceSpilled > 0 but
	// disk.Len() == 0 (no whole-mock disk entries).
	m1 := &models.Mock{
		Name: "dup-name",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "/a"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("A", 16*1024)},
		},
	}
	m2 := &models.Mock{
		Name: "dup-name",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "/b"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "small"},
		},
	}
	m3 := &models.Mock{
		Name: "",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "/empty"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}
	spilled, err := d.SpillResponseInPlace(m1)
	require.NoError(t, err)
	require.True(t, spilled)
	require.Equal(t, 0, d.Len())

	resident := []*models.Mock{m1, m2, m3}
	got, err := a.loadPerTestMocksWithStartup(resident, d, models.MockFilterParams{}, time.Time{}, time.Time{}, false)
	require.NoError(t, err)
	require.Len(t, got, 3, "empty DiskMocks must return resident directly without dedupByName dropping duplicate/empty names")
}

// TestStoreMocks_LaxMidStreamENOSPC_NoResponseLossAndNoSpurious507 proves that
// when /tmp hits ENOSPC mid-stream during lax-mode in-place response spilling:
//  1. Responses already written before ENOSPC remain durably readable and
//     hydratable from disk/mem.
//  2. The mock that hits ENOSPC and all subsequent mocks retain their original
//     HTTPResp intact in memory (zero response loss) with zero stranded bytes
//     in DiskMocks.fileBuf, so disk.Flush() succeeds.
//  3. When remaining resident bytes still fit under hardResidentBudgetBytes,
//     StoreMocksStream and StoreMocksBatch+CommitStoreMocks succeed with 200 OK
//     (zero spurious 507); when remaining resident bytes exceed the ceiling,
//     they still fail fast with ErrStoreMocksSpillBudgetExceeded.
func TestStoreMocks_LaxMidStreamENOSPC_NoResponseLossAndNoSpurious507(t *testing.T) {
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
	// Pin container limit = 16 MiB (90% hard ceiling = 14.4 MiB) and
	// GOMEMLIMIT = 16 MiB -> BudgetBytes = 3.36 MiB (lazy trigger = 1.68 MiB),
	// DiskMocks mem cap = 4 MiB. Setting KEPLOY_MEMORY_LIMIT_BYTES keeps this
	// deterministic even inside a host cgroup with a larger MemoryMax.
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(16<<20))
	prevLimit := debug.SetMemoryLimit(16 << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	pad := strings.Repeat("E", 64*1024)
	buildMocks := func(n int) []*models.Mock {
		out := make([]*models.Mock, n)
		for i := range out {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			out[i] = &models.Mock{
				Name: fmt.Sprintf("enospc-http-%03d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/e/%d", i), ProtoMajor: 1, ProtoMinor: 1},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf("%03d:%s", i, pad)},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}
		return out
	}

	installENOSPCHook := func(t *testing.T, maxDiskBytes int64) *atomic.Int64 {
		t.Helper()
		var written atomic.Int64
		restore := proxyPkg.SetDiskMocksWriteAtForTest(func(f *os.File, b []byte, off int64) (int, error) {
			if written.Load()+int64(len(b)) > maxDiskBytes {
				return 0, syscall.ENOSPC
			}
			n, err := f.WriteAt(b, off)
			written.Add(int64(n))
			return n, err
		})
		t.Cleanup(restore)
		return &written
	}

	verifyAllMocksIntact := func(t *testing.T, a *Agent, total int) {
		t.Helper()
		storedIface, ok := a.clientMocks.Load(uint64(0))
		require.True(t, ok)
		st := storedIface.(*ClientMockStorage)
		t.Cleanup(func() {
			if st.diskMocks != nil {
				_ = st.diskMocks.Close()
			}
		})
		require.NotNil(t, st.diskMocks)
		require.Len(t, st.filtered, total)

		var spilledCnt, residentCnt int
		for i, m := range st.filtered {
			wantBody := fmt.Sprintf("%03d:%s", i, pad)
			if m.HasSpilledResponse() {
				spilledCnt++
				require.Nil(t, m.Spec.HTTPResp, "spilled mock %d must have nil HTTPResp", i)
				cp := m.ShallowCopy()
				require.NoError(t, cp.HydrateResponse(), "spilled mock %d must hydrate cleanly after ENOSPC", i)
				require.NotNil(t, cp.Spec.HTTPResp)
				require.Equal(t, wantBody, cp.Spec.HTTPResp.Body)
			} else {
				residentCnt++
				require.NotNil(t, m.Spec.HTTPResp, "unspilled mock %d must retain intact HTTPResp on ENOSPC", i)
				require.Equal(t, wantBody, m.Spec.HTTPResp.Body)
			}
		}
		require.Greater(t, spilledCnt, 60, "mocks before ENOSPC should have spilled to mem/disk")
		require.Greater(t, residentCnt, 0, "mocks at/after ENOSPC must stay resident without loss")
		require.Equal(t, total, spilledCnt+residentCnt)
	}

	// 160 * 64 KiB = 10 MiB total (> 8 MiB 50% lax trigger): first ~4 MiB spills
	// into d.mem, next ~1 MiB batch flushes durably to d.f, then ENOSPC hits on
	// the second 1 MiB batch; remaining ~5 MiB fits comfortably under
	// hardResidentBudgetBytes (14.4 MiB = 90% of 16 MiB) -> MUST succeed with zero loss.
	t.Run("StoreMocksStream fits under hard ceiling after ENOSPC", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		written := installENOSPCHook(t, 1536<<10)
		a := strictAgent(false)
		mocks := buildMocks(160)
		raw := encodeStreamBody(t, mocks, nil)
		dec := gob.NewDecoder(bytes.NewReader(raw))
		var hdr models.MockStreamHeader
		require.NoError(t, dec.Decode(&hdr))
		require.NoError(t, a.StoreMocksStream(context.Background(), hdr, dec))
		require.Greater(t, written.Load(), int64(0), "test must have exercised real disk writes before ENOSPC")
		verifyAllMocksIntact(t, a, 160)
	})

	t.Run("StoreMocksBatch+Commit fits under hard ceiling after ENOSPC", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		written := installENOSPCHook(t, 1536<<10)
		a := strictAgent(false)
		mocks := buildMocks(160)
		id, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: len(mocks)})
		require.NoError(t, err)
		_, err = a.StoreMocksBatch(context.Background(), id, 0, models.MockBatchHeader{Seq: 0, Count: len(mocks)}, encodeBatchMocks(t, mocks))
		require.NoError(t, err)
		require.NoError(t, a.CommitStoreMocks(context.Background(), id))
		require.Greater(t, written.Load(), int64(0))
		verifyAllMocksIntact(t, a, 160)
	})

	// 352 * 64 KiB = 22 MiB total: after ~5 MiB spills before ENOSPC,
	// remaining ~17 MiB exceeds hardResidentBudgetBytes (14.4 MiB) -> 507.
	t.Run("StoreMocksStream over hard ceiling after ENOSPC returns 507", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		installENOSPCHook(t, 1536<<10)
		a := strictAgent(false)
		mocks := buildMocks(352)
		raw := encodeStreamBody(t, mocks, nil)
		dec := gob.NewDecoder(bytes.NewReader(raw))
		var hdr models.MockStreamHeader
		require.NoError(t, dec.Decode(&hdr))
		err := a.StoreMocksStream(context.Background(), hdr, dec)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrStoreMocksSpillBudgetExceeded)
		require.ErrorContains(t, err, syscall.ENOSPC.Error())
	})
}

// TestStoreMocks_UnboundedHostUnwritableTmpNeverTouchesTmp proves that on an
// unbounded host (!resBudget.Bounded) in lax mode, maybeSpillInPlace never
// attempts to open /tmp and never fails with ENOSPC or 507 even when TMPDIR is
// unwritable and payload size exceeds the synthetic default-1GiB cache budget.
func TestStoreMocks_UnboundedHostUnwritableTmpNeverTouchesTmp(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("file"), 0o644))
	t.Setenv("TMPDIR", notADir)

	a := strictAgent(false)
	unbounded := proxyPkg.MockMemoryBudget{
		BudgetBytes: 1 << 20, // synthetic cache budget
		LimitBytes:  3 << 20,
		Source:      "default-1GiB(30%)",
		Bounded:     false,
	}
	st := mockIngestState{
		storage:        &ClientMockStorage{},
		strictDisk:     false,
		resBudget:      unbounded,
		resBudgetBytes: hardResidentBudgetBytes(unbounded),
	}
	require.Equal(t, int64(0), st.resBudgetBytes)

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	body := strings.Repeat("U", 64*1024)
	for i := 0; i < 48; i++ { // 3 MiB > synthetic 1 MiB BudgetBytes
		ts := base.Add(time.Duration(i) * time.Millisecond)
		m := &models.Mock{
			Name: fmt.Sprintf("unbounded-lax-%02d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/u/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		require.NoError(t, a.routeAndBoundMock(&st, m, true))
	}
	require.Nil(t, st.disk, "unbounded lax ingest must never create a spill DiskMocks store")
	require.False(t, st.diskInitAttempted, "unbounded lax ingest must never touch /tmp")
	require.NoError(t, st.diskInitErr)
	require.Len(t, st.storage.filtered, 48)
	for i, m := range st.storage.filtered {
		require.NotNil(t, m.Spec.HTTPResp, "mock %d must remain intact in RAM", i)
		require.Equal(t, body, m.Spec.HTTPResp.Body)
	}
}

// TestStoreMocks_Rejected507DoesNotMutateRecordedContainerKeyTally verifies
// that a rejected StoreMocks call (HTTP 507 budget exceeded) never overwrites
// containerkey.Default's recorded tally from an earlier accepted set.
func TestStoreMocks_Rejected507DoesNotMutateRecordedContainerKeyTally(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t.Cleanup(func() { containerkey.Default.SetRecorded(&containerkey.RecordedTally{}) })

	// Seed a clean recorded tally where key is ambiguous (two instances in one scope).
	const key = "container:svc-a:80@0123456789ab"
	var seed containerkey.RecordedTally
	mA1 := recordedFromContainer("a1", models.HTTP, key, "inst-1", "scope-1")
	mA2 := recordedFromContainer("a2", models.HTTP, key, "inst-2", "scope-1")
	seed.Add(mA1)
	seed.Add(mA2)
	containerkey.Default.SetRecorded(&seed)
	require.True(t, containerkey.Default.RecordedAmbiguous(mA1), "precondition: seeded tally marks key ambiguous")

	// Reject a StoreMocks call that exceeds the container ceiling; it must
	// NOT clobber containerkey.Default with the rejected request's tally.
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(128<<10))
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
	a := strictAgent(false)
	big := make([]*models.Mock, 8)
	for i := range big {
		big[i] = &models.Mock{
			Name: fmt.Sprintf("reject-%d", i),
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				GenericResponses: []models.Payload{{Message: []models.OutputBinary{{Data: strings.Repeat("X", 64*1024)}}}},
			},
		}
	}
	err := a.StoreMocks(context.Background(), big, nil)
	require.ErrorIs(t, err, ErrStoreMocksSpillBudgetExceeded)
	require.True(t, containerkey.Default.RecordedAmbiguous(mA1),
		"rejected 507 StoreMocks must not overwrite containerkey.Default recorded tally")
}

// TestStoreMocks_AutomaticContainerTwoStageLaxSpill verifies that automatic
// container-bounded lax spilling (!FromEnv):
//  1. With GOMEMLIMIT set and ample headroom (trigger <= 90% of GOMEMLIMIT),
//     keeps the initial LaxSpillTriggerBytes responses resident while overflow
//     is below 10% of the container, then retroactively spills on deep overflow
//     (>= 10%) or non-spillable headroom pressure without double-counting
//     pending Stage 1 spills.
//  2. With tight GOMEMLIMIT (trigger > 90% of GOMEMLIMIT, as in tight pods
//     where LaxSpillTriggerBytes >= GOMEMLIMIT), retroactively spills
//     immediately on Stage 1.
//  3. Without GOMEMLIMIT, keeps the initial 35% trigger resident for near-trigger
//     overflow (< 10% of container) and retroactively spills once overflow
//     reaches 10% of the container so GOGC=100 stays bounded on large corpora.
func TestStoreMocks_AutomaticContainerTwoStageLaxSpill(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	base := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	body := strings.Repeat("Z", 64*1024)
	makeHTTP := func(i int) *models.Mock {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		return &models.Mock{
			Name: fmt.Sprintf("auto-http-%02d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/auto/%d", i), ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}

	t.Run("with GOMEMLIMIT keeps near-trigger resident then retro-spills at 10 pct without double-count", func(t *testing.T) {
		a := strictAgent(false)
		// 2 MiB container + 1.8 MiB GOMEMLIMIT => LaxSpillTriggerBytes = 1 MiB (16 * 64 KiB <= 90% of 1.8 MiB),
		// deepTrigger = 10% (~204 KiB => 4 * 64 KiB = 256 KiB).
		resBudget := proxyPkg.MockMemoryBudget{
			ContainerBytes:  2 << 20,
			GoMemLimitBytes: 1800 << 10,
			BudgetBytes:     1500 << 10,
			Bounded:         true,
			FromEnv:         false,
		}
		st := mockIngestState{
			storage:        &ClientMockStorage{},
			resBudget:      resBudget,
			resBudgetBytes: 1500 << 10,
		}
		t.Cleanup(func() {
			if st.disk != nil {
				_ = st.disk.Close()
			}
		})
		// Ingest 18 HTTP mocks: mocks 0..14 (~999 KiB with metadata) stay
		// resident; mock 15 crosses the 1 MiB trigger so mocks 15..17 spill
		// (192 KiB < 204 KiB deepTrigger) without retroactive dump.
		for i := 0; i < 18; i++ {
			require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(i), true))
		}
		require.NoError(t, a.flushPendingSpills(&st))
		require.NotNil(t, st.disk)
		require.Equal(t, 3, st.disk.SpilledResponses(), "only near-trigger overflow should spill before 10 pct deep trigger")
		require.NotNil(t, st.storage.filtered[0].Spec.HTTPResp, "initial mock must stay resident in RAM")
		require.Nil(t, st.storage.filtered[17].Spec.HTTPResp, "overflow mock must be spilled")

		// 1 more overflow mock pushes laxOverflowBytes to 256 KiB >= 204 KiB:
		// triggers Stage 2 retroactive spill of all 15 initial resident mocks
		// with exact SpilledResponses() == 19 (no duplicate spilling).
		require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(18), true))
		require.NoError(t, a.flushPendingSpills(&st))
		require.Equal(t, 19, st.disk.SpilledResponses(), "deep overflow must retro-spill initial mocks with exact count")
		require.Nil(t, st.storage.filtered[0].Spec.HTTPResp)
		require.Zero(t, st.laxResidentRespBytes)
	})

	t.Run("with GOMEMLIMIT non-spillable headroom rescue flushes pending spills without double-count", func(t *testing.T) {
		a := strictAgent(false)
		resBudget := proxyPkg.MockMemoryBudget{
			ContainerBytes:  2 << 20,
			GoMemLimitBytes: 1800 << 10,
			BudgetBytes:     1500 << 10,
			Bounded:         true,
			FromEnv:         false,
		}
		st := mockIngestState{
			storage:        &ClientMockStorage{},
			resBudget:      resBudget,
			resBudgetBytes: 1500 << 10,
		}
		t.Cleanup(func() {
			if st.disk != nil {
				_ = st.disk.Close()
			}
		})
		// Ingest mocks 0..14 resident (~999 KiB), then pre-open a zero-mem-cap
		// DiskMocks so Stage 1 overflow mocks 15..17 queue into d.pendingSpills
		// (exercising FlushPendingSpills before retroactive spill).
		for i := 0; i < 15; i++ {
			require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(i), true))
		}
		zeroCapDisk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 0)
		require.NoError(t, err)
		st.disk = zeroCapDisk
		st.storage.diskMocks = zeroCapDisk
		for i := 15; i < 18; i++ {
			require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(i), true))
		}
		require.True(t, st.disk.HasPendingSpills(), "precondition: Stage 1 overflow mocks must sit in pendingSpills before headroom rescue")
		require.Greater(t, st.laxResidentRespBytes, int64(0), "precondition: initial HTTP mocks must still be resident before headroom rescue")

		// Non-spillable mock pushes residentBytes > resBudgetBytes: must flush
		// pending Stage 1 spills first and retro-spill initial 15 exactly once.
		bigGeneric := &models.Mock{
			Name: "auto-generic-rescue",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				GenericResponses: []models.Payload{{Message: []models.OutputBinary{{Data: strings.Repeat("G", 600*1024)}}}},
			},
		}
		require.NoError(t, a.routeAndBoundMock(&st, bigGeneric, true))
		require.NoError(t, a.flushPendingSpills(&st))
		require.Equal(t, 18, st.disk.SpilledResponses(), "headroom rescue must spill all 18 HTTP mocks with zero duplicates")
		require.Nil(t, st.storage.filtered[0].Spec.HTTPResp)
		require.Zero(t, st.laxResidentRespBytes)
	})

	t.Run("with generous GOMEMLIMIT between 70 and 90 pct keeps near-trigger resident", func(t *testing.T) {
		a := strictAgent(false)
		// Models a 1400 MiB pod with GOMEMLIMIT=1150 MiB (~82% of container):
		// here 2 MiB container + 1300 KiB GOMEMLIMIT => 1 MiB trigger (~78.8%
		// of GOMEMLIMIT, above 70% but <= 90%) stays in Stage 1 overflow-only
		// until 10% deep overflow.
		resBudget := proxyPkg.MockMemoryBudget{
			ContainerBytes:  2 << 20,
			GoMemLimitBytes: 1300 << 10,
			BudgetBytes:     1200 << 10,
			Bounded:         true,
			FromEnv:         false,
		}
		st := mockIngestState{
			storage:        &ClientMockStorage{},
			resBudget:      resBudget,
			resBudgetBytes: 1800 << 10,
		}
		t.Cleanup(func() {
			if st.disk != nil {
				_ = st.disk.Close()
			}
		})
		for i := 0; i < 18; i++ {
			require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(i), true))
		}
		require.NoError(t, a.flushPendingSpills(&st))
		require.NotNil(t, st.disk)
		require.Equal(t, 3, st.disk.SpilledResponses(), "generous GOMEMLIMIT (<=90 pct) must spill only near-trigger overflow")
		require.NotNil(t, st.storage.filtered[0].Spec.HTTPResp, "initial mock must stay resident before deep overflow")
		require.Nil(t, st.storage.filtered[17].Spec.HTTPResp, "overflow mock must be spilled")

		require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(18), true))
		require.NoError(t, a.flushPendingSpills(&st))
		require.Equal(t, 19, st.disk.SpilledResponses(), "deep overflow must still retro-spill all mocks")
		require.Nil(t, st.storage.filtered[0].Spec.HTTPResp)
		require.Zero(t, st.laxResidentRespBytes)
	})

	t.Run("with tight GOMEMLIMIT retro-spills immediately on Stage 1", func(t *testing.T) {
		a := strictAgent(false)
		// Models a tight pod where GOMEMLIMIT <= LaxSpillTriggerBytes:
		// here 2 MiB container + 1 MiB GOMEMLIMIT => 1 MiB trigger > 90% of 1 MiB.
		resBudget := proxyPkg.MockMemoryBudget{
			ContainerBytes:  2 << 20,
			GoMemLimitBytes: 1 << 20,
			BudgetBytes:     1500 << 10,
			Bounded:         true,
			FromEnv:         false,
		}
		st := mockIngestState{
			storage:        &ClientMockStorage{},
			resBudget:      resBudget,
			resBudgetBytes: 1500 << 10,
		}
		t.Cleanup(func() {
			if st.disk != nil {
				_ = st.disk.Close()
			}
		})
		for i := 0; i < 17; i++ {
			require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(i), true))
		}
		require.NoError(t, a.flushPendingSpills(&st))
		require.NotNil(t, st.disk)
		require.Equal(t, 17, st.disk.SpilledResponses(), "tight GOMEMLIMIT must retroactively spill immediately on Stage 1")
		require.Nil(t, st.storage.filtered[0].Spec.HTTPResp)
		require.Zero(t, st.laxResidentRespBytes)
	})

	t.Run("without GOMEMLIMIT defers retroactive spill until 10 pct deep overflow", func(t *testing.T) {
		a := strictAgent(false)
		// 2 MiB container, GoMemLimitBytes == 0 =>
		// LaxSpillTriggerBytes = 35% (~716 KiB = 11 * 64 KiB + partial),
		// deepTrigger = 10% (~204 KiB = 4 * 64 KiB).
		resBudget := proxyPkg.MockMemoryBudget{
			ContainerBytes: 2 << 20,
			BudgetBytes:    1500 << 10,
			Bounded:        true,
			FromEnv:        false,
		}
		st := mockIngestState{
			storage:        &ClientMockStorage{},
			resBudget:      resBudget,
			resBudgetBytes: 1500 << 10,
		}
		t.Cleanup(func() {
			if st.disk != nil {
				_ = st.disk.Close()
			}
		})
		// Ingest 13 HTTP mocks (~832 KiB): mocks 0..10 stay resident, mocks 11..12
		// spill (128 KiB overflow < 204 KiB deepTrigger) without retro-spilling.
		for i := 0; i < 13; i++ {
			require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(i), true))
		}
		require.NoError(t, a.flushPendingSpills(&st))
		require.NotNil(t, st.disk)
		require.Equal(t, 2, st.disk.SpilledResponses(), "near-trigger overflow must keep initial trigger resident")
		require.NotNil(t, st.storage.filtered[0].Spec.HTTPResp)
		require.Nil(t, st.storage.filtered[12].Spec.HTTPResp)

		// Ingest 2 more HTTP mocks (total overflow 256 KiB >= 204 KiB deepTrigger):
		// triggers Stage 2 retroactive spill of all prior resident HTTP mocks.
		for i := 13; i < 15; i++ {
			require.NoError(t, a.routeAndBoundMock(&st, makeHTTP(i), true))
		}
		require.NoError(t, a.flushPendingSpills(&st))
		require.Equal(t, 15, st.disk.SpilledResponses(), "deep overflow must retroactively spill all initial HTTP mocks")
		require.Nil(t, st.storage.filtered[0].Spec.HTTPResp)
		require.Zero(t, st.laxResidentRespBytes)
	})
}

// TestStoreMocks_ShippedStrictModeMatchesTwoStageTriggerForLegacyHTTP verifies
// that in shipped default mode (strictMockWindow: true) with an already-open
// strict disk store, legacy pre-v3.6.128 HTTP recordings (EligibleForDisk=false)
// follow the exact same LaxSpillTriggerBytes and two-stage spill rules as lax
// mode instead of parking eagerly from the first mock.
func TestStoreMocks_ShippedStrictModeMatchesTwoStageTriggerForLegacyHTTP(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	a := strictAgent(true)

	d, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	body := strings.Repeat("S", 64*1024)
	makeLegacy := func(i int) *models.Mock {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		m := &models.Mock{
			Name: fmt.Sprintf("strict-legacy-%02d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/legacy/%d", i), ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.DeriveLifetime()
		require.False(t, proxyPkg.EligibleForDisk(m))
		return m
	}

	// 2 MiB container + 1.8 MiB GOMEMLIMIT => trigger = 1 MiB (16 * 64 KiB).
	st := mockIngestState{
		storage:           &ClientMockStorage{diskMocks: d},
		disk:              d,
		strictDisk:        true,
		diskInitAttempted: true,
		resBudget: proxyPkg.MockMemoryBudget{
			ContainerBytes:  2 << 20,
			GoMemLimitBytes: 1800 << 10,
			BudgetBytes:     540 << 10,
			Bounded:         true,
		},
		resBudgetBytes: 1800 << 10,
	}

	// First 12 legacy mocks (~768 KiB < 1 MiB trigger) stay 100% in RAM even
	// though strict st.disk is already open!
	for i := 0; i < 12; i++ {
		require.NoError(t, a.routeAndBoundMock(&st, makeLegacy(i), true))
	}
	require.NoError(t, a.flushPendingSpills(&st))
	require.Equal(t, 0, d.SpilledResponses(), "shipped strict mode must not park legacy answers below trigger")
	for i := 0; i < 12; i++ {
		require.NotNil(t, st.storage.filtered[i].Spec.HTTPResp)
	}

	// 6 more legacy mocks cross the 1 MiB trigger -> Stage 1 parks only the
	// overflow mocks while keeping the initial 1 MiB resident.
	for i := 12; i < 18; i++ {
		require.NoError(t, a.routeAndBoundMock(&st, makeLegacy(i), true))
	}
	require.NoError(t, a.flushPendingSpills(&st))
	require.Greater(t, d.SpilledResponses(), 0)
	require.Less(t, d.SpilledResponses(), 18)
	require.NotNil(t, st.storage.filtered[0].Spec.HTTPResp)
	require.Nil(t, st.storage.filtered[17].Spec.HTTPResp)
}

// TestStoreMocks_ReReadsRaisedContainerLimitBeforeRefusing507 verifies that
// when the live container limit (KEPLOY_MEMORY_LIMIT_BYTES) is raised in place
// above the stale budget cached at session begin, checkResidentMockBudget
// re-reads it before refusing with HTTP 507.
func TestStoreMocks_ReReadsRaisedContainerLimitBeforeRefusing507(t *testing.T) {
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(16<<20))
	var resident int64 = 9 << 20
	big := &models.Mock{
		Name: "resized-pod-mysql",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.TextResultSet{
						ColumnCount: 1,
						Rows: []*mysql.TextRow{{
							Values: []mysql.ColumnEntry{{Name: "v", Value: strings.Repeat("R", 2<<20)}},
						}},
					},
				},
			}},
		},
	}
	// Stale ceiling from an earlier 10 MiB limit (9 MiB), but live limit is now
	// 16 MiB (90% = 14.4 MiB) -> 11 MiB MUST succeed without 507 and update the
	// caller's cached budget in place.
	budget := int64(9 << 20)
	require.NoError(t, checkResidentMockBudget(&resident, &budget, 0, big, nil))
	require.Equal(t, (int64(16<<20)*90)/100, budget)
}

// TestFinalizeClientMocks_DefersClosingSupersededStoreUntilNextFilterUpdate
// verifies that storing set 2 keeps set 1's on-disk store open until set 2's
// first UpdateMockParams replaces the proxy pool, so a kept-alive app polling
// between sets never fails with "disk mocks: store closed".
func TestFinalizeClientMocks_DefersClosingSupersededStoreUntilNextFilterUpdate(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "128KiB")
	a := strictAgent(true)
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	a.Proxy = &nonRetainingWindowedProxy{mm: mm}

	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	body1 := strings.Repeat("1", 96*1024)
	body2 := strings.Repeat("2", 96*1024)
	makeSet := func(prefix, body string) []*models.Mock {
		out := make([]*models.Mock, 4)
		for i := range out {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			out[i] = &models.Mock{
				Name: fmt.Sprintf("%s-%d", prefix, i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/%s/%d", prefix, i), ProtoMajor: 1, ProtoMinor: 1},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}
		return out
	}

	raw1 := encodeStreamBody(t, makeSet("set1", body1), nil)
	dec1 := gob.NewDecoder(bytes.NewReader(raw1))
	var hdr1 models.MockStreamHeader
	require.NoError(t, dec1.Decode(&hdr1))
	require.NoError(t, a.StoreMocksStream(context.Background(), hdr1, dec1))
	st1 := func() *ClientMockStorage {
		v, ok := a.clientMocks.Load(uint64(0))
		require.True(t, ok)
		return v.(*ClientMockStorage)
	}()
	require.NotEmpty(t, st1.filtered)
	set1Parked := st1.filtered[len(st1.filtered)-1]
	require.True(t, set1Parked.HasSpilledResponse())

	// Store set 2: set 1's store must remain open until set 2's first filter update.
	raw2 := encodeStreamBody(t, makeSet("set2", body2), nil)
	dec2 := gob.NewDecoder(bytes.NewReader(raw2))
	var hdr2 models.MockStreamHeader
	require.NoError(t, dec2.Decode(&hdr2))
	require.NoError(t, a.StoreMocksStream(context.Background(), hdr2, dec2))
	st2 := func() *ClientMockStorage {
		v, ok := a.clientMocks.Load(uint64(0))
		require.True(t, ok)
		return v.(*ClientMockStorage)
	}()
	defer func() {
		if st2.diskMocks != nil {
			_ = st2.diskMocks.Close()
		}
		a.closeAllRetiredDisks()
	}()

	// Before UpdateMockParams for set 2, a background call reading set 1's parked
	// answer MUST still hydrate cleanly (no "store closed").
	cpBefore := set1Parked.ShallowCopy()
	require.NoError(t, cpBefore.HydrateResponse())
	require.NotNil(t, cpBefore.Spec.HTTPResp)
	require.Equal(t, body1, cpBefore.Spec.HTTPResp.Body)

	// After set 2's first UpdateMockParams replaces the proxy pool, set 1's
	// retired store MUST be closed cleanly (no FD leak).
	require.NoError(t, a.UpdateMockParams(context.Background(), models.MockFilterParams{
		AfterTime:  base.Add(-time.Second),
		BeforeTime: base.Add(time.Minute),
	}))
	cpAfter := set1Parked.ShallowCopy()
	require.ErrorContains(t, cpAfter.HydrateResponse(), "store closed")
}
