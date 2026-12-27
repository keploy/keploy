package agent

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeOriginCapIDListMock(idx int, idsPerMock int, base time.Time) *models.Mock {
	var sb strings.Builder
	sb.Grow(idsPerMock*20 + 32)
	sb.WriteString(`{"ids":[`)
	for j := 0; j < idsPerMock; j++ {
		if j > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"id%06dx%07d"`, idx, j)
	}
	sb.WriteString(`]}`)
	ts := base.Add(time.Duration(idx) * time.Millisecond)
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    fmt.Sprintf("mock-cap-%06d", idx),
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "Http",
				"lifetime": "per-test",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    fmt.Sprintf("http://127.0.0.1:8097/items/%d", idx),
				Header: map[string]string{"Host": "127.0.0.1:8097"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       sb.String(),
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(500 * time.Microsecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func assertUnclearNotRecordedContract(t *testing.T, opts dynamicval.Options) {
	t.Helper()
	// Unknown opaque / UUID tokens NOT in the indexed prefix must return
	// VerdictUnclear ("I don't know") inside a test, NEVER VerdictDifferent.
	vOpaque, _, reasonOpaque := dynamicval.MatchValueVerdict("id000999x0000001", "id999999x0000001", opts)
	if vOpaque != dynamicval.VerdictUnclear {
		t.Fatalf("opaque unknown under IndexIncomplete: got %v (%q), want VerdictUnclear", vOpaque, reasonOpaque)
	}
	vUUID, _, reasonUUID := dynamicval.MatchValueVerdict(
		"550e8400-e29b-41d4-a716-446655440001",
		"550e8400-e29b-41d4-a716-446655449999",
		opts,
	)
	if vUUID != dynamicval.VerdictUnclear {
		t.Fatalf("UUID under IndexIncomplete: got %v (%q), want VerdictUnclear", vUUID, reasonUUID)
	}
	// Plain words and plain numbers still return VerdictDifferent.
	vWord, _, reasonWord := dynamicval.MatchValueVerdict("silver", "gold", opts)
	if vWord != dynamicval.VerdictDifferent {
		t.Fatalf("plain word under IndexIncomplete: got %v (%q), want VerdictDifferent", vWord, reasonWord)
	}
	vNum, _, reasonNum := dynamicval.MatchValueVerdict("1900001", "8900001", opts)
	if vNum != dynamicval.VerdictDifferent {
		t.Fatalf("plain number under IndexIncomplete: got %v (%q), want VerdictDifferent", vNum, reasonNum)
	}
}

// TestOriginIndexBuildBudgetCap_64MiB verifies the real 64 MiB build-table
// limit across prebuilt ingest (AddMock, staged Agent) and the on-demand old
// walk (RangeAllRecordedSetRequestsOnly), using only public APIs present on
// 1b38a584a5 so RED-first runs directly against the uncapped base.
func TestOriginIndexBuildBudgetCap_64MiB(t *testing.T) {
	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	// 1,200 mocks x 1,078 unique 16-char IDs (~20 KB each) = 1,293,600
	// distinct IDs (~103 MiB estimated mutable tables), well over 64 MiB.
	const totalMocks = 1200
	const idsPerMock = 1078

	t.Run("prebuilt_and_old_walk_stop_at_64mib_and_return_unclear", func(t *testing.T) {
		b := integrations.NewOriginIndexBuilder()
		stoppedAt := -1
		for i := 0; i < totalMocks; i++ {
			m := makeOriginCapIDListMock(i, idsPerMock, base)
			b.AddMock(m, m.Name)
			if b.Failed() && stoppedAt < 0 {
				stoppedAt = i + 1
				break
			}
		}
		if stoppedAt <= 0 || stoppedAt >= totalMocks {
			t.Fatalf("prebuilt builder did not stop early at 64 MiB cap (stoppedAt=%d total=%d)", stoppedAt, totalMocks)
		}
		snap := b.Freeze()
		if !snap.Ready() || !snap.Incomplete() || snap.KnownSet() != nil {
			t.Fatalf("prebuilt snapshot after 64 MiB cap: ready=%v incomplete=%v ks=%v",
				snap.Ready(), snap.Incomplete(), snap.KnownSet() != nil)
		}

		// Prebuilt budget-exceeded snapshot fails closed without triggering a
		// redundant full-set RangeAll scan.
		mmPre := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mmPre.Close()
		var preRangeCalls atomic.Int64
		mmPre.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			preRangeCalls.Add(1)
			return nil
		})
		mmPre.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return snap, integrations.PrebuiltOriginIndexIncomplete
		})
		mmPre.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mmPre.ServeExactTest("t1", nil)
		optsPre := integrations.DynamicValOptions(mmPre, base.Add(time.Minute))
		if !optsPre.IndexIncomplete || optsPre.OriginIndexComplete() {
			t.Fatal("inside test: prebuilt budget-exceeded snapshot must set opts.IndexIncomplete=true and OriginIndexComplete=false")
		}
		if got := preRangeCalls.Load(); got != 0 {
			t.Fatalf("prebuilt budget-exceeded path scanned disk %d times; want 0", got)
		}
		assertUnclearNotRecordedContract(t, optsPre)
		// Inside a test with a capped index, only inbound values count as
		// known so measured durations and rotated tokens are not refused while
		// IndexIncomplete disables their complete-index exceptions.
		if vKnown, _, _ := dynamicval.MatchValueVerdict("id999999x0000001", "id000001x0000001", optsPre); vKnown != dynamicval.VerdictUnclear {
			t.Fatalf("inside test: capped index partial-prefix value got %v, want VerdictUnclear", vKnown)
		}
		// Outside every test, budget-capped options judge as if complete while
		// still treating values in the frozen partial prefix as known.
		mmPre.ServeExactPool(models.PoolKeyNone, nil)
		optsPreOut := integrations.DynamicValOptions(mmPre, base.Add(time.Minute))
		if optsPreOut.IndexIncomplete || optsPreOut.OriginIndexComplete() || !optsPreOut.IndexBudgetCapped {
			t.Fatalf("outside test: want IndexIncomplete=false OriginIndexComplete=false IndexBudgetCapped=true, got incomplete=%v complete=%v capped=%v",
				optsPreOut.IndexIncomplete, optsPreOut.OriginIndexComplete(), optsPreOut.IndexBudgetCapped)
		}
		if vKnown, _, _ := dynamicval.MatchValueVerdict("id999999x0000001", "id000001x0000001", optsPreOut); vKnown != dynamicval.VerdictDifferent {
			t.Fatalf("outside test: partial-prefix known value got %v, want VerdictDifferent", vKnown)
		}

		// Old-walk fallback path (PrebuiltOriginIndexAbsent) enforces the same
		// 64 MiB cap, halts RangeAllRecordedSetRequestsOnly early, releases
		// build tables, and returns VerdictUnclear.
		runtime.GC()
		var beforeStats, afterStats runtime.MemStats
		runtime.ReadMemStats(&beforeStats)

		mmOld := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mmOld.Close()
		var visited atomic.Int64
		mmOld.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for i := 0; i < totalMocks; i++ {
				idx := i
				if !visit(fmt.Sprintf("mock-cap-%06d", idx), func() (*models.Mock, error) {
					visited.Add(1)
					return makeOriginCapIDListMock(idx, idsPerMock, base), nil
				}) {
					return nil
				}
			}
			return nil
		})
		mmOld.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mmOld.ServeExactTest("t1", nil)

		optsOld := integrations.DynamicValOptions(mmOld, base.Add(time.Minute))
		if !optsOld.IndexIncomplete || optsOld.OriginIndexComplete() {
			t.Fatal("inside test: old-walk path over 64 MiB cap must set opts.IndexIncomplete=true")
		}
		gotVisited := visited.Load()
		if gotVisited <= 0 || gotVisited >= totalMocks {
			t.Fatalf("old-walk path visited %d/%d mocks; want early stop at 64 MiB cap", gotVisited, totalMocks)
		}
		assertUnclearNotRecordedContract(t, optsOld)

		runtime.GC()
		runtime.ReadMemStats(&afterStats)
		retainedMB := 0.0
		if afterStats.HeapAlloc > beforeStats.HeapAlloc {
			retainedMB = float64(afterStats.HeapAlloc-beforeStats.HeapAlloc) / (1024 * 1024)
		}
		t.Logf("CAP_64MIB stoppedAt=%d/%d oldWalkVisited=%d/%d retainedHeapDeltaMB=%.2f",
			stoppedAt, totalMocks, gotVisited, totalMocks, retainedMB)
		if retainedMB > 24.0 {
			t.Fatalf("old-walk retained heap delta after 64 MiB freeze = %.2f MB; want <= 24 MB (mutable tables freed, compact frozen partial kept)", retainedMB)
		}
	})

	t.Run("agent_staged_ingest_exceeds_64mib_returns_incomplete_and_unclear", func(t *testing.T) {
		ctx := context.Background()
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &prebuiltOriginTestProxy{mm: mm}
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)
		defer closeAgentDiskMocks(a)

		const stagedMocks = 1000
		const batchSize = 200
		stagingID, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: stagedMocks})
		if err != nil {
			t.Fatalf("BeginStoreMocks: %v", err)
		}
		for seq := 0; seq < stagedMocks/batchSize; seq++ {
			var buf bytes.Buffer
			enc := gob.NewEncoder(&buf)
			for j := 0; j < batchSize; j++ {
				m := makeOriginCapIDListMock(seq*batchSize+j, idsPerMock, base)
				if err := enc.Encode(m); err != nil {
					t.Fatalf("encode mock: %v", err)
				}
			}
			if _, err := a.StoreMocksBatch(ctx, stagingID, seq, models.MockBatchHeader{Seq: seq, Count: batchSize}, gob.NewDecoder(&buf)); err != nil {
				t.Fatalf("StoreMocksBatch %d: %v", seq, err)
			}
		}
		if err := a.CommitStoreMocks(ctx, stagingID); err != nil {
			t.Fatalf("CommitStoreMocks: %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: base.Add(time.Hour),
			Exact: &models.ExactServing{Stage: true},
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}
		_, state := mm.PrebuiltOriginIndex()
		if state != integrations.PrebuiltOriginIndexIncomplete {
			t.Fatalf("staged agent PrebuiltOriginIndex state = %v, want Incomplete", state)
		}
		mm.ServeExactTest("t1", nil)
		opts := integrations.DynamicValOptions(mm, base.Add(time.Minute))
		if !opts.IndexIncomplete || opts.OriginIndexComplete() {
			t.Fatal("inside test: expected opts.IndexIncomplete=true after staged ingest exceeded 64 MiB")
		}
		assertUnclearNotRecordedContract(t, opts)
	})

	t.Run("under_64mib_cap_stays_complete_and_frozen", func(t *testing.T) {
		b := integrations.NewOriginIndexBuilder()
		for i := 0; i < 100; i++ {
			m := makeOriginCapIDListMock(i, 20, base)
			b.AddMock(m, m.Name)
		}
		if b.Failed() {
			t.Fatal("small set tripped 64 MiB cap unexpectedly")
		}
		snap := b.Freeze()
		if snap.Incomplete() || snap.KnownSet() == nil || !snap.KnownSet().Frozen() {
			t.Fatalf("small set snapshot not complete/frozen: incomplete=%v ks=%v",
				snap.Incomplete(), snap.KnownSet() != nil)
		}
		if !snap.KnownSet().FromOutside("id000042x0000007") {
			t.Fatal("expected recorded answer ID to be present in complete frozen snapshot")
		}
	})
}
