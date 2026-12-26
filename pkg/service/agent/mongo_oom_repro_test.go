package agent

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func setBatchSpillHooks(
	t *testing.T,
	onSpill func(idx int, m *models.Mock, spiller *batchResponseSpiller),
	beforeRestore func(idx int, spiller *batchResponseSpiller),
) {
	t.Helper()
	batchSpillHooksMu.Lock()
	prevOnSpill := testOnBatchSpill
	prevBeforeRestore := testBeforeBatchRestore
	testOnBatchSpill = onSpill
	testBeforeBatchRestore = beforeRestore
	batchSpillHooksMu.Unlock()
	t.Cleanup(func() {
		batchSpillHooksMu.Lock()
		testOnBatchSpill = prevOnSpill
		testBeforeBatchRestore = prevBeforeRestore
		batchSpillHooksMu.Unlock()
	})
}

func newOOMTestAgent(t *testing.T, strict bool) (*Agent, *retainingMgrProxy) {
	t.Helper()
	prevHooks := ActiveHooks
	RegisterHooks(&captureHook{})
	t.Cleanup(func() { ActiveHooks = prevHooks })

	a := strictAgent(strict)
	proxy := &retainingMgrProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
	a.Proxy = proxy
	t.Cleanup(proxy.mm.Close)
	t.Cleanup(func() {
		a.closeAllStaging()
		a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	})
	return a, proxy
}

func makeLargeMongoMock(name string, lifetime models.Lifetime, ts time.Time, payloadBytes int) *models.Mock {
	body := strings.Repeat("a", payloadBytes)
	section := fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"%s","payload":"%s"}],"id":0,"ns":"app.audit_entries"},"ok":1} }`, name, body)
	reqSection := `{ SectionSingle msg: {"getMore":12345,"collection":"audit_entries","$db":"app"} }`
	metaType := "mocks"
	if lifetime != models.LifetimePerTest {
		metaType = "config"
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": metaType, "operation": "getMore"},
			MongoRequests: []models.MongoRequest{{
				Header:  &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{Sections: []string{reqSection}},
			}},
			MongoResponses: []models.MongoResponse{{
				Header:  &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{Sections: []string{section}},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: lifetime},
	}
}

func makeSmallHTTP2Mock(name string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP2,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTP2Req: &models.HTTP2Req{
				Method: "POST",
				URL:    "/v1/events",
				Body:   `{"ok":true}`,
			},
			HTTP2Resp: &models.HTTP2Resp{
				StatusCode: 200,
				Body:       `{"ack":true}`,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}

func readProcStatusMB(field string) float64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, field+":") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
					return kb / 1024.0
				}
			}
		}
	}
	return -1
}

func logMem(t *testing.T, phase string) (heapAllocMB, vmHwmMB, rssAnonMB float64) {
	t.Helper()
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	heapAllocMB = float64(ms.HeapAlloc) / (1024 * 1024)
	heapInuseMB := float64(ms.HeapInuse) / (1024 * 1024)
	vmHwmMB = readProcStatusMB("VmHWM")
	rssAnonMB = readProcStatusMB("RssAnon")
	t.Logf("[MEM %-24s] HeapAlloc=%.1fMiB HeapInuse=%.1fMiB RssAnon=%.1fMiB VmHWM=%.1fMiB",
		phase, heapAllocMB, heapInuseMB, rssAnonMB, vmHwmMB)
	return heapAllocMB, vmHwmMB, rssAnonMB
}

// TestRepro_MongoReplayOOM reproduces a 12,000-mock / multi-MB Mongo getMore
// replay memory blowup under a 1200 MiB (GOMEMLIMIT=688 MiB) cgroup budget and
// records live HeapAlloc, RssAnon, VmHWM, and DiskMocks spill stats.
func TestRepro_MongoReplayOOM(t *testing.T) {
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1258291200")
	prevLimit := debug.SetMemoryLimit(688 << 20)
	defer debug.SetMemoryLimit(prevLimit)

	largeBootCount := 120
	largeBootBytes := 4 << 20 // 4 MiB each -> ~480 MiB raw boot Mongo replies
	largePerTestCount := 40
	largePerTestBytes := 2 << 20

	if v := os.Getenv("REPRO_LARGE_BOOT_COUNT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			largeBootCount = n
		}
	}
	if v := os.Getenv("REPRO_LARGE_BOOT_MB"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			largeBootBytes = n << 20
		}
	}

	const (
		bootDNSCount   = 2000
		bootMongoCount = 1500
		perTestMongo   = 8000
		perTestHTTP    = 300
		perTestHTTP2   = 200
	)
	totalFiltered := perTestMongo + perTestHTTP + perTestHTTP2
	totalUnfiltered := bootDNSCount + bootMongoCount

	ctx := context.Background()
	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	a, _ := newOOMTestAgent(t, true)

	baselineHeapMB, _, _ := logMem(t, "baseline")

	stagingID, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   totalFiltered,
		UnfilteredCount: totalUnfiltered,
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}

	seq := 0
	sendBatch := func(mocks []*models.Mock) {
		var buf bytes.Buffer
		enc := gob.NewEncoder(&buf)
		hdr := models.MockBatchHeader{Seq: seq, Count: len(mocks)}
		if err := enc.Encode(hdr); err != nil {
			t.Fatalf("encode hdr seq=%d: %v", seq, err)
		}
		for _, m := range mocks {
			if err := enc.Encode(m); err != nil {
				t.Fatalf("encode mock seq=%d: %v", seq, err)
			}
		}
		dec := gob.NewDecoder(&buf)
		var decodedHdr models.MockBatchHeader
		if err := dec.Decode(&decodedHdr); err != nil {
			t.Fatalf("decode hdr seq=%d: %v", seq, err)
		}
		if _, err := a.StoreMocksBatch(ctx, stagingID, seq, decodedHdr, dec); err != nil {
			t.Fatalf("StoreMocksBatch seq=%d: %v", seq, err)
		}
		seq++
	}

	// 1. Stream per-test filtered mocks (small batches to isolate steady-state storage from sender batching).
	batch := make([]*models.Mock, 0, 100)
	flush := func() {
		if len(batch) > 0 {
			sendBatch(batch)
			batch = batch[:0]
		}
	}
	for i := 0; i < perTestMongo; i++ {
		sz := 2048
		if i < largePerTestCount {
			sz = largePerTestBytes
		}
		ts := base.Add(time.Duration(10+i) * 10 * time.Millisecond)
		batch = append(batch, makeLargeMongoMock(fmt.Sprintf("pt-mongo-%d", i), models.LifetimePerTest, ts, sz))
		if sz >= 1<<20 || len(batch) >= 200 {
			flush()
		}
	}
	for i := 0; i < perTestHTTP; i++ {
		ts := base.Add(time.Duration(10+i) * 20 * time.Millisecond)
		m := makeScaleHTTPMock(fmt.Sprintf("pt-http-%d", i), fmt.Sprintf("/api/%d", i), ts)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		batch = append(batch, m)
		if len(batch) >= 200 {
			flush()
		}
	}
	for i := 0; i < perTestHTTP2; i++ {
		ts := base.Add(time.Duration(10+i) * 20 * time.Millisecond)
		batch = append(batch, makeSmallHTTP2Mock(fmt.Sprintf("pt-h2-%d", i), ts))
		if len(batch) >= 200 {
			flush()
		}
	}
	flush()

	// 2. Stream unfiltered/boot mocks (2,000 DNS + 1,500 Mongo incl. multi-MB getMore replies).
	for i := 0; i < bootDNSCount; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		batch = append(batch, makeScaleDNSMock(fmt.Sprintf("boot-dns-%d", i), fmt.Sprintf("svc-%d.internal", i%50), ts))
		if len(batch) >= 200 {
			flush()
		}
	}
	flush()
	for i := 0; i < bootMongoCount; i++ {
		sz := 2048
		if i < largeBootCount {
			sz = largeBootBytes
		}
		ts := base.Add(time.Duration(i) * time.Millisecond)
		batch = append(batch, makeLargeMongoMock(fmt.Sprintf("boot-mongo-%d", i), models.LifetimeSession, ts, sz))
		if sz >= 1<<20 || len(batch) >= 200 {
			flush()
		}
	}
	flush()

	if err := a.CommitStoreMocks(ctx, stagingID); err != nil {
		t.Fatalf("CommitStoreMocks: %v", err)
	}

	rawStorage, ok := a.clientMocks.Load(uint64(0))
	if !ok || rawStorage == nil {
		t.Fatalf("storage[0] nil after CommitStoreMocks")
	}
	storage := rawStorage.(*ClientMockStorage)

	t.Logf("[STORAGE] filteredDisk=%v (count=%d spilled=%d estBytes=%.1fMiB) unfilteredDisk=%v (count=%d spilled=%d estBytes=%.1fMiB)",
		storage.diskMocks != nil,
		storage.diskMocks.Len(),
		storage.diskMocks.SpilledResponses(),
		float64(storage.diskMocks.EstimatedDecodedBytes())/(1024*1024),
		storage.unfilteredDisk != nil,
		storage.unfilteredDisk.Len(),
		storage.unfilteredDisk.SpilledResponses(),
		float64(storage.unfilteredDisk.EstimatedDecodedBytes())/(1024*1024),
	)
	logMem(t, "after-commit")

	// 3. Pass 1 staging (UseMappingBased=false, BaseTime + first test window).
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:       models.BaseTime,
		BeforeTime:      base.Add(5 * time.Second),
		UseMappingBased: false,
	}); err != nil {
		t.Fatalf("UpdateMockParams Pass 1 BaseTime: %v", err)
	}
	pass1HeapMB, pass1HwmMB, _ := logMem(t, "after-pass1-basetime")

	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:       base.Add(100 * time.Millisecond),
		BeforeTime:      base.Add(2 * time.Second),
		UseMappingBased: false,
	}); err != nil {
		t.Fatalf("UpdateMockParams Pass 1 tc-1: %v", err)
	}
	logMem(t, "after-pass1-tc1")

	// 4. Pass 2 staging (UseMappingBased=true, BaseTime).
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:       models.BaseTime,
		BeforeTime:      base.Add(5 * time.Second),
		UseMappingBased: true,
	}); err != nil {
		t.Fatalf("UpdateMockParams Pass 2 BaseTime: %v", err)
	}
	pass2HeapMB, pass2HwmMB, _ := logMem(t, "after-pass2-basetime")

	t.Logf("[SUMMARY] unfSpilled=%d pass1Heap=%.1fMiB pass1HWM=%.1fMiB pass2Heap=%.1fMiB pass2HWM=%.1fMiB",
		storage.unfilteredDisk.SpilledResponses(), pass1HeapMB, pass1HwmMB, pass2HeapMB, pass2HwmMB)

	// Red-first assertions: must spill large boot Mongo responses and keep
	// live Go heap bounded well under 180 MiB even with ~480 MiB of boot
	// Mongo getMore payloads.
	if storage.unfilteredDisk.SpilledResponses() < largeBootCount {
		t.Errorf("unfilteredDisk.SpilledResponses()=%d, want >= %d (large boot Mongo responses should spill out of RAM)",
			storage.unfilteredDisk.SpilledResponses(), largeBootCount)
	}
	// Measure live heap delta above pre-test baseline so prior tests in a
	// full-package run cannot push an otherwise bounded working set over cap.
	pass1DeltaMB := pass1HeapMB - baselineHeapMB
	pass2DeltaMB := pass2HeapMB - baselineHeapMB
	if pass1DeltaMB > 180 {
		t.Errorf("Pass 1 live HeapAlloc delta=%.1f MiB (abs=%.1f, baseline=%.1f) exceeds 180 MiB budget with large boot Mongo responses",
			pass1DeltaMB, pass1HeapMB, baselineHeapMB)
	}
	if pass2DeltaMB > 180 {
		t.Errorf("Pass 2 live HeapAlloc delta=%.1f MiB (abs=%.1f, baseline=%.1f) exceeds 180 MiB budget with large boot Mongo responses",
			pass2DeltaMB, pass2HeapMB, baselineHeapMB)
	}

	// Verify spilled boot Mongo mock hydrates cleanly back to its exact payload.
	loadedUnf, err := storage.unfilteredDisk.LoadByNames([]string{"boot-mongo-0"})
	if err != nil || len(loadedUnf) != 1 {
		t.Fatalf("LoadByNames(boot-mongo-0): len=%d err=%v", len(loadedUnf), err)
	}
	boot0 := loadedUnf[0]
	if !boot0.HasSpilledResponse() {
		t.Fatalf("boot-mongo-0 should have HasSpilledResponse()==true before hydrate")
	}
	if len(boot0.Spec.MongoResponses) != 0 {
		t.Fatalf("boot-mongo-0 should have elided Spec.MongoResponses before hydrate, got %d", len(boot0.Spec.MongoResponses))
	}
	if err := boot0.HydrateResponse(); err != nil {
		t.Fatalf("boot-mongo-0 HydrateResponse: %v", err)
	}
	if len(boot0.Spec.MongoResponses) != 1 {
		t.Fatalf("boot-mongo-0 after HydrateResponse: got %d responses, want 1", len(boot0.Spec.MongoResponses))
	}
	opMsg, ok := boot0.Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
	if !ok || len(opMsg.Sections) != 1 || len(opMsg.Sections[0]) < largeBootBytes {
		t.Fatalf("boot-mongo-0 hydrated payload mismatch: ok=%v sections=%d", ok, len(opMsg.Sections))
	}
}

// TestStoreMocksBatch_OversizedBatchSpillsResponseBodies proves StoreMocksBatch
// keeps RAM bounded via rollback-safe temp response spilling even if an older
// sender packs many multi-MB HTTP/Mongo mocks into a single HTTP batch, and
// leaves zero partial stage mutations on a mid-batch decode error.
func TestStoreMocksBatch_OversizedBatchSpillsResponseBodies(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)

	const count = 8
	const payloadBytes = 3 << 20 // 24 MiB total > 8 MiB batchSpillThresholdBytes

	makeOversizedReplyMock := func(name string, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.Mongo,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config"},
				MongoRequests: []models.MongoRequest{{
					Header:  &models.MongoHeader{Opcode: 2004},
					Message: &models.MongoOpQuery{FullCollectionName: "app.items", Query: `{}`},
				}},
				MongoResponses: []models.MongoResponse{{
					Header:  &models.MongoHeader{Opcode: 1},
					Message: &models.MongoOpReply{Documents: []string{strings.Repeat("r", payloadBytes)}},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(2 * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}
	makeOversizedCompressedMock := func(name string, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.Mongo,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config"},
				MongoRequests: []models.MongoRequest{{
					Header:  &models.MongoHeader{Opcode: 2013},
					Message: &models.MongoOpMessage{Sections: []string{`{"find":"items"}`}},
				}},
				MongoResponses: []models.MongoResponse{{
					Header: &models.MongoHeader{Opcode: 2012},
					Message: &models.MongoOpCompressed{
						OriginalOpcode:   2013,
						UncompressedSize: int32(payloadBytes),
						CompressedData:   bytes.Repeat([]byte("c"), payloadBytes),
					},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(2 * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}
	makeOversizedHTTPMock := func(name string, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config"},
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://svc.internal/blob",
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: http.StatusOK,
					Body:       strings.Repeat("h", payloadBytes),
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(2 * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}

	mocks := []*models.Mock{
		makeLargeMongoMock("big-batch-mongo-0", models.LifetimeSession, base, payloadBytes),
		makeLargeMongoMock("big-batch-mongo-1", models.LifetimeSession, base.Add(1*time.Millisecond), payloadBytes),
		makeLargeMongoMock("big-batch-mongo-2", models.LifetimeSession, base.Add(2*time.Millisecond), payloadBytes),
		makeOversizedReplyMock("big-batch-reply-3", base.Add(3*time.Millisecond)),
		makeOversizedCompressedMock("big-batch-compressed-4", base.Add(4*time.Millisecond)),
		makeOversizedHTTPMock("big-batch-http-5", base.Add(5*time.Millisecond)),
		makeLargeMongoMock("big-batch-mongo-6", models.LifetimeSession, base.Add(6*time.Millisecond), payloadBytes),
		makeLargeMongoMock("big-batch-mongo-7", models.LifetimeSession, base.Add(7*time.Millisecond), payloadBytes),
	}

	a, _ := newOOMTestAgent(t, true)
	var batchSpilledCount atomic.Int64
	var spillCallbackCount atomic.Int64
	setBatchSpillHooks(t, func(idx int, m *models.Mock, spiller *batchResponseSpiller) {
		batchSpilledCount.Add(1)
		spillCallbackCount.Add(1)
		if m.Spec.HTTPResp != nil || len(m.Spec.MongoResponses) != 0 {
			t.Errorf("batch spill callback idx=%d: response was not elided during decode", idx)
		}
		if runtime.GOOS == "linux" && spiller.path != "" {
			t.Errorf("batch spill temp file %q was not unlinked immediately on linux", spiller.path)
		}
	}, nil)

	id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   0,
		UnfilteredCount: count,
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}

	// 1. Mid-batch truncated stream after spilling must fail and leave stage untouched.
	var truncBuf bytes.Buffer
	encTrunc := gob.NewEncoder(&truncBuf)
	hdrTrunc := models.MockBatchHeader{Seq: 0, Count: count}
	if err := encTrunc.Encode(hdrTrunc); err != nil {
		t.Fatalf("encode trunc hdr: %v", err)
	}
	for i := 0; i < count-1; i++ {
		if err := encTrunc.Encode(mocks[i]); err != nil {
			t.Fatalf("encode trunc mock %d: %v", i, err)
		}
	}
	// Truncate mid-stream so final decode fails after temp spiller was created.
	decTrunc := gob.NewDecoder(&truncBuf)
	var decodedTruncHdr models.MockBatchHeader
	if err := decTrunc.Decode(&decodedTruncHdr); err != nil {
		t.Fatalf("decode trunc hdr: %v", err)
	}
	if _, err := a.StoreMocksBatch(ctx, id, 0, decodedTruncHdr, decTrunc); err == nil {
		t.Fatalf("expected error on truncated oversized batch, got nil")
	}
	// Truncated decode processed 7 x 3 MiB mocks before EOF -> at least 4 spilled
	// during decode even though ingestStagedMockLocked never ran.
	truncSpills := batchSpilledCount.Load()
	if truncSpills < 4 {
		t.Fatalf("truncated batch decode spilled %d responses, want >= 4", truncSpills)
	}

	// 2. Full valid oversized batch at seq=0 must now succeed (proving seq=0 was not mutated)
	// and must spill 5 responses during decode (mocks 2..6; mock 7 is last so it skips spilling).
	beforeFull := batchSpilledCount.Load()
	spillCallbackCount.Store(0)
	hdr0, dec0 := encodeBatch(t, 0, mocks)
	resp0, err := a.StoreMocksBatch(ctx, id, 0, hdr0, dec0)
	if err != nil || !resp0.IsSuccess || resp0.Ingested != count {
		t.Fatalf("full oversized batch: resp=%+v err=%v", resp0, err)
	}
	fullSpills := batchSpilledCount.Load() - beforeFull
	if fullSpills != 5 || spillCallbackCount.Load() != 5 {
		t.Fatalf("full oversized batch decode spilled %d (callbacks=%d), want 5", fullSpills, spillCallbackCount.Load())
	}
	if err := a.CommitStoreMocks(ctx, id); err != nil {
		t.Fatalf("CommitStoreMocks: %v", err)
	}

	rawStorage, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		t.Fatalf("storage missing after commit")
	}
	st := rawStorage.(*ClientMockStorage)
	if st.unfilteredDisk == nil || st.unfilteredDisk.SpilledResponses() != count {
		t.Fatalf("unfilteredDisk spilled = %d, want %d", st.unfilteredDisk.SpilledResponses(), count)
	}

	// Hydrate each spilled response type (MongoOpReply, MongoOpCompressed, HTTP,
	// and final MongoOpMessage) and verify payloads survived batch spilling intact.
	checkHydrated := func(name string) *models.Mock {
		t.Helper()
		got, err := st.unfilteredDisk.LoadByNames([]string{name})
		if err != nil || len(got) != 1 {
			t.Fatalf("LoadByNames(%s): len=%d err=%v", name, len(got), err)
		}
		if err := got[0].HydrateResponse(); err != nil {
			t.Fatalf("HydrateResponse(%s): %v", name, err)
		}
		return got[0]
	}

	replyMock := checkHydrated("big-batch-reply-3")
	if opReply, ok := replyMock.Spec.MongoResponses[0].Message.(*models.MongoOpReply); !ok || len(opReply.Documents) != 1 || len(opReply.Documents[0]) != payloadBytes {
		t.Fatalf("hydrated MongoOpReply payload corrupted: ok=%v", ok)
	}
	compMock := checkHydrated("big-batch-compressed-4")
	if opComp, ok := compMock.Spec.MongoResponses[0].Message.(*models.MongoOpCompressed); !ok || len(opComp.CompressedData) != payloadBytes {
		t.Fatalf("hydrated MongoOpCompressed payload corrupted: ok=%v", ok)
	}
	httpMock := checkHydrated("big-batch-http-5")
	if httpMock.Spec.HTTPResp == nil || len(httpMock.Spec.HTTPResp.Body) != payloadBytes {
		t.Fatalf("hydrated HTTP payload corrupted")
	}
	lastMock := checkHydrated("big-batch-mongo-7")
	if opMsg, ok := lastMock.Spec.MongoResponses[0].Message.(*models.MongoOpMessage); !ok || len(opMsg.Sections) != 1 || len(opMsg.Sections[0]) < payloadBytes {
		t.Fatalf("hydrated last MongoOpMessage payload corrupted")
	}
}

// TestStoreMocksBatch_MidBatchRestoreErrorInvalidatesStage verifies that a
// spiller.restore failure at j > 0 closes and removes the stage so retries
// receive ErrStoreMocksStageNotFound instead of duplicating mocks 0..j-1.
func TestStoreMocksBatch_MidBatchRestoreErrorInvalidatesStage(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 15, 11, 30, 0, 0, time.UTC)

	const count = 6
	const payloadBytes = 3 << 20 // 18 MiB > 8 MiB threshold -> mocks 2..5 spill
	mocks := make([]*models.Mock, 0, count)
	for i := 0; i < count; i++ {
		mocks = append(mocks, makeLargeMongoMock(fmt.Sprintf("restore-fail-%d", i), models.LifetimeSession, base.Add(time.Duration(i)*time.Millisecond), payloadBytes))
	}

	a, _ := newOOMTestAgent(t, true)
	// Let mocks 0, 1, 2 ingest cleanly, then close the spill fd before restoring
	// mock 3 (j == 3 > 0) so spiller.restore returns a real read error mid-batch.
	setBatchSpillHooks(t, nil, func(idx int, spiller *batchResponseSpiller) {
		if idx == 3 && spiller != nil && spiller.f != nil {
			_ = spiller.f.Close()
		}
	})

	id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   0,
		UnfilteredCount: count,
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}
	st, ok := a.lookupStage(id)
	if !ok {
		t.Fatalf("lookupStage(%q) = false before batch", id)
	}

	hdr0, dec0 := encodeBatch(t, 0, mocks)
	if _, err := a.StoreMocksBatch(ctx, id, 0, hdr0, dec0); err == nil || !strings.Contains(err.Error(), "restore spilled mock") {
		t.Fatalf("expected mid-batch restore error, got %v", err)
	}

	// Stage must be closed and removed from a.staging.
	st.mu.Lock()
	closed := st.closed
	st.mu.Unlock()
	if !closed {
		t.Fatalf("stage was not closed after mid-batch restore error")
	}
	if _, stillPresent := a.lookupStage(id); stillPresent {
		t.Fatalf("stage %q still present in a.staging after mid-batch restore error", id)
	}

	// Subsequent StoreMocksBatch retry and CommitStoreMocks must both fail with
	// ErrStoreMocksStageNotFound (never duplicating mocks 0..2).
	setBatchSpillHooks(t, nil, nil)
	hdrRetry, decRetry := encodeBatch(t, 0, mocks)
	if _, err := a.StoreMocksBatch(ctx, id, 0, hdrRetry, decRetry); !errors.Is(err, ErrStoreMocksStageNotFound) {
		t.Fatalf("retry StoreMocksBatch returned %v, want ErrStoreMocksStageNotFound", err)
	}
	if err := a.CommitStoreMocks(ctx, id); !errors.Is(err, ErrStoreMocksStageNotFound) {
		t.Fatalf("CommitStoreMocks returned %v, want ErrStoreMocksStageNotFound", err)
	}
}

// TestBeginStoreMocks_WiresUnfilteredWindowExtractorAndSortByReqTime proves
// batched-v1 BeginStoreMocks wires SetSortByReqTime + SetWindowKeyExtractor
// identically to StoreMocksStream so Pass-2 UnfilteredWindow key lookup and
// ReqTimestampMock ordering work even when ResTimestampMock order is inverted.
func TestBeginStoreMocks_WiresUnfilteredWindowExtractorAndSortByReqTime(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1258291200")
	a, _ := newOOMTestAgent(t, true)

	// Register an answer-placed HTTP predicate for this test so PlaceOf(m) uses
	// ResTimestampMock (base+20s) while reqTsNano uses ReqTimestampMock
	// (base+1s). Without SetSortByReqTime(), unfilteredDisk sorts by placeTsNano
	// and places http-early-req LAST instead of FIRST.
	unregAnswerPlaced := models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool {
		return m != nil && m.Spec.Metadata["answerPlacedOrderProbe"] == "true"
	})
	t.Cleanup(unregAnswerPlaced)

	httpEarlyReq := makeScaleHTTPMock("http-early-req", "/api/answer-placed", base.Add(1*time.Second))
	httpEarlyReq.Spec.Metadata = map[string]string{
		"type":                     "mocks",
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		"answerPlacedOrderProbe":   "true",
	}
	httpEarlyReq.Spec.ReqTimestampMock = base.Add(1 * time.Second)
	httpEarlyReq.Spec.ResTimestampMock = base.Add(20 * time.Second)
	httpEarlyReq.TestModeInfo.Lifetime = models.LifetimePerTest
	httpEarlyReq.DeriveLifetime()
	if !models.IsAnswerPlaced(httpEarlyReq) || !models.PlaceOf(httpEarlyReq).Equal(base.Add(20*time.Second)) {
		t.Fatalf("test invariant broken: expected httpEarlyReq to be answer-placed at ResTimestampMock (+20s), got place=%v", models.PlaceOf(httpEarlyReq))
	}

	dnsEarly := makeScaleDNSMock("dns-early", "early.internal", base.Add(2*time.Second))
	dnsEarly.Spec.ReqTimestampMock = base.Add(2 * time.Second)
	dnsEarly.Spec.ResTimestampMock = base.Add(3 * time.Second)

	bootMongo := makeLargeMongoMock("boot-mongo-pinned", models.LifetimeSession, base.Add(5*time.Second), 16*1024)
	bootMongo.Spec.ReqTimestampMock = base.Add(5 * time.Second)
	bootMongo.Spec.ResTimestampMock = base.Add(6 * time.Second)

	// Pass unsorted mocks through BeginStoreMocks.
	mocks := []*models.Mock{dnsEarly, bootMongo, httpEarlyReq}

	id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   0,
		UnfilteredCount: len(mocks),
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}
	hdr0, dec0 := encodeBatch(t, 0, mocks)
	if _, err := a.StoreMocksBatch(ctx, id, 0, hdr0, dec0); err != nil {
		t.Fatalf("StoreMocksBatch: %v", err)
	}
	if err := a.CommitStoreMocks(ctx, id); err != nil {
		t.Fatalf("CommitStoreMocks: %v", err)
	}

	rawStorage, _ := a.clientMocks.Load(uint64(0))
	st := rawStorage.(*ClientMockStorage)
	if st.unfilteredDisk == nil {
		t.Fatalf("unfilteredDisk nil")
	}
	// WindowKeyExtractor must have indexed DNS keys and marked Mongo pinned.
	pinned, err := st.unfilteredDisk.LoadPinnedWithIdx()
	if err != nil {
		t.Fatalf("LoadPinnedWithIdx: %v", err)
	}
	if len(pinned) != 1 || pinned[0].Mock.Name != "boot-mongo-pinned" {
		t.Fatalf("LoadPinnedWithIdx got %d mocks, want 1 (boot-mongo-pinned)", len(pinned))
	}
	dnsIdxs, err := st.unfilteredDisk.LookupWindowKeyGlobalIdxs("dns\x00early.internal.:1")
	if err != nil || len(dnsIdxs) == 0 {
		t.Fatalf("LookupWindowKeyGlobalIdxs(dns\\x00early.internal.:1) = (%v, %v); WindowKeyExtractor not wired in BeginStoreMocks", dnsIdxs, err)
	}
	// SetSortByReqTime must order by ReqTimestampMock:
	// http-early-req (Req=1s, Place/Res=20s) before dns-early (Req=2s) before boot-mongo-pinned (Req=5s).
	allUnf, err := st.unfilteredDisk.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(allUnf) != 3 || allUnf[0].Name != "http-early-req" || allUnf[1].Name != "dns-early" || allUnf[2].Name != "boot-mongo-pinned" {
		t.Fatalf("unfilteredDisk order = [%s, %s, %s], want [http-early-req, dns-early, boot-mongo-pinned]",
			allUnf[0].Name, allUnf[1].Name, allUnf[2].Name)
	}
}

// TestBeginStoreMocks_LargeReadThroughNotSpilledInUnfilteredDisk proves large
// (>= 16 KiB) Mongo and HTTP read-through mocks stored in unfilteredDisk are
// never spilled and remain matchable via MatchReadThrough after UpdateMockParams.
func TestBeginStoreMocks_LargeReadThroughNotSpilledInUnfilteredDisk(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 15, 12, 30, 0, 0, time.UTC)

	mongoRT := makeSyntheticMongoRT(0, 16*1024, base)
	httpRT := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"destAddr": "cfg.internal:80",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://cfg.internal/v1/flags",
				Header: map[string]string{"Host": "cfg.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: http.StatusOK,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"flags":"` + strings.Repeat("r", 16*1024) + `"}`,
			},
			ReqTimestampMock: base.Add(time.Millisecond),
			ResTimestampMock: base.Add(3 * time.Millisecond),
		},
	}
	if !models.MarkReadThrough(httpRT) {
		t.Fatal("httpRT failed MarkReadThrough")
	}
	httpKey, ok := models.ReadThroughKey(httpRT)
	if !ok {
		t.Fatal("httpRT failed ReadThroughKey")
	}
	httpRT.Name = models.ReadThroughMockName(httpKey)

	a, proxy := newOOMTestAgent(t, true)
	id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   0,
		UnfilteredCount: 2,
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}
	hdr, dec := encodeBatch(t, 0, []*models.Mock{mongoRT.DeepCopy(), httpRT.DeepCopy()})
	if _, err := a.StoreMocksBatch(ctx, id, 0, hdr, dec); err != nil {
		t.Fatalf("StoreMocksBatch: %v", err)
	}
	if err := a.CommitStoreMocks(ctx, id); err != nil {
		t.Fatalf("CommitStoreMocks: %v", err)
	}

	rawStorage, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		t.Fatal("storage missing after commit")
	}
	st := rawStorage.(*ClientMockStorage)
	if st.unfilteredDisk == nil {
		t.Fatal("expected unfilteredDisk != nil")
	}
	if got := st.unfilteredDisk.SpilledResponses(); got != 0 {
		t.Fatalf("unfilteredDisk.SpilledResponses() = %d, want 0 for read-through mocks", got)
	}

	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:       models.BaseTime,
		BeforeTime:      base.Add(time.Hour),
		UseMappingBased: false,
	}); err != nil {
		t.Fatalf("UpdateMockParams: %v", err)
	}

	mongoProbe := mongoRT.DeepCopy()
	mongoProbe.Spec.MongoResponses = nil
	gotMongo, matchedMongo := proxy.mm.MatchReadThrough(mongoProbe)
	if !matchedMongo || gotMongo == nil || gotMongo.Name != mongoRT.Name {
		t.Fatalf("MatchReadThrough(mongoRT) = (%v, %v), want %q", gotMongo, matchedMongo, mongoRT.Name)
	}

	httpProbe := httpRT.DeepCopy()
	httpProbe.Spec.HTTPResp = nil
	gotHTTP, matchedHTTP := proxy.mm.MatchReadThrough(httpProbe)
	if !matchedHTTP || gotHTTP == nil || gotHTTP.Name != httpRT.Name {
		t.Fatalf("MatchReadThrough(httpRT) = (%v, %v), want %q", gotHTTP, matchedHTTP, httpRT.Name)
	}
}

// TestBeginStoreMocks_LaxBudgetTriggersUnfilteredDisk proves BeginStoreMocks
// enables unfilteredDisk in lax mode (disk == nil, UnfilteredCount <=
// unfilteredResidentLimit) when UnfilteredCount*3072 exceeds resBudget.BudgetBytes.
func TestBeginStoreMocks_LaxBudgetTriggersUnfilteredDisk(t *testing.T) {
	ctx := context.Background()
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "")
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
	// 4 MiB container limit -> BudgetBytes ~= 880 KiB (0.3 * 0.7 * 4 MiB).
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "4194304")

	resBudget := proxyPkg.ResolveMockMemoryBudget(zap.NewNop())
	const unfCount = 500 // <= unfilteredResidentLimit (1024)
	if unfCount > unfilteredResidentLimit {
		t.Fatalf("test invariant broken: unfCount=%d > unfilteredResidentLimit=%d", unfCount, unfilteredResidentLimit)
	}
	if int64(unfCount)*3072 <= resBudget.BudgetBytes {
		t.Fatalf("test invariant broken: %d*3072 <= BudgetBytes(%d)", unfCount, resBudget.BudgetBytes)
	}

	a, _ := newOOMTestAgent(t, false)
	id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   0,
		UnfilteredCount: unfCount,
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}
	st, ok := a.lookupStage(id)
	if !ok {
		t.Fatalf("lookupStage(%q) = false", id)
	}
	if st.disk != nil {
		t.Fatalf("expected st.disk == nil in lax mode, got non-nil")
	}
	if st.unfilteredDisk == nil {
		t.Fatalf("expected st.unfilteredDisk != nil when UnfilteredCount(%d)*3072 > BudgetBytes(%d)", unfCount, resBudget.BudgetBytes)
	}

	// Control: small unfiltered count under the budget stays resident in lax mode.
	idSmall, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   0,
		UnfilteredCount: 10,
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks small: %v", err)
	}
	stSmall, ok := a.lookupStage(idSmall)
	if !ok {
		t.Fatalf("lookupStage(%q) = false", idSmall)
	}
	if stSmall.unfilteredDisk != nil {
		t.Fatalf("expected stSmall.unfilteredDisk == nil when 10*3072 <= BudgetBytes(%d)", resBudget.BudgetBytes)
	}
}

func TestDiskStoreMemBudgetBytes_EdgeCases(t *testing.T) {
	cases := []struct {
		name   string
		budget int64
		want   int64
	}{
		{"zero", 0, defaultDiskStoreMemCapBytes},
		{"negative", -1, defaultDiskStoreMemCapBytes},
		{"tiny_floor", 1 << 20, minDiskStoreMemCapBytes},
		{"scaled_206MiB", 206 << 20, (206 << 20) / 512},
		{"huge_cap", 10 << 30, defaultDiskStoreMemCapBytes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := diskStoreMemBudgetBytes(proxyPkg.MockMemoryBudget{BudgetBytes: tc.budget})
			if got != tc.want {
				t.Fatalf("diskStoreMemBudgetBytes(%d) = %d, want %d", tc.budget, got, tc.want)
			}
		})
	}
}

// TestDiskStoreMemBudget_EnforcedInBeginAndStream verifies both BeginStoreMocks
// and StoreMocksStream pass diskStoreMemBudgetBytes(resBudget) to DiskMocks so
// ResidentBytes stays capped below the 512 KiB default under a 1200 MiB budget.
func TestDiskStoreMemBudget_EnforcedInBeginAndStream(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)

	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1258291200")
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
	prevLimit := debug.SetMemoryLimit(688 << 20)
	defer debug.SetMemoryLimit(prevLimit)

	resBudget := proxyPkg.ResolveMockMemoryBudget(zap.NewNop())
	wantCap := diskStoreMemBudgetBytes(resBudget)
	if wantCap >= defaultDiskStoreMemCapBytes {
		t.Fatalf("expected scaled cap < %d under 1200 MiB budget, got %d", defaultDiskStoreMemCapBytes, wantCap)
	}

	const mockCount = 36
	const payloadBytes = 1 << 20 // 36 MiB total: well above scaled cap and default cap

	t.Run("BeginStoreMocks", func(t *testing.T) {
		a, _ := newOOMTestAgent(t, true)
		id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
			FilteredCount:   mockCount,
			UnfilteredCount: 0,
		})
		if err != nil {
			t.Fatalf("BeginStoreMocks: %v", err)
		}
		for i := 0; i < mockCount; i++ {
			m := makeLargeMongoMock(fmt.Sprintf("pt-begin-%d", i), models.LifetimePerTest, base.Add(time.Duration(i)*time.Millisecond), payloadBytes)
			hdr, dec := encodeBatch(t, i, []*models.Mock{m})
			if _, err := a.StoreMocksBatch(ctx, id, i, hdr, dec); err != nil {
				t.Fatalf("StoreMocksBatch %d: %v", i, err)
			}
		}
		if err := a.CommitStoreMocks(ctx, id); err != nil {
			t.Fatalf("CommitStoreMocks: %v", err)
		}
		rawStorage, ok := a.clientMocks.Load(uint64(0))
		if !ok {
			t.Fatal("storage missing after BeginStoreMocks commit")
		}
		st := rawStorage.(*ClientMockStorage)
		if st.diskMocks == nil {
			t.Fatal("expected diskMocks != nil")
		}
		if got := st.diskMocks.ResidentBytes(); got > wantCap {
			t.Fatalf("BeginStoreMocks diskMocks.ResidentBytes() = %d, want <= %d", got, wantCap)
		}
		if got := st.diskMocks.DiskBytes(); got == 0 {
			t.Fatalf("BeginStoreMocks diskMocks.DiskBytes() = 0, want > 0 once scaled budget %d is exceeded", wantCap)
		}
	})

	t.Run("StoreMocksStream", func(t *testing.T) {
		a, _ := newOOMTestAgent(t, true)
		var buf bytes.Buffer
		enc := gob.NewEncoder(&buf)
		for i := 0; i < mockCount; i++ {
			m := makeLargeMongoMock(fmt.Sprintf("pt-stream-%d", i), models.LifetimePerTest, base.Add(time.Duration(i)*time.Millisecond), payloadBytes)
			if err := enc.Encode(m); err != nil {
				t.Fatalf("encode stream mock %d: %v", i, err)
			}
		}
		hdr := models.MockStreamHeader{FilteredCount: mockCount, UnfilteredCount: 0}
		if err := a.StoreMocksStream(ctx, hdr, gob.NewDecoder(&buf)); err != nil {
			t.Fatalf("StoreMocksStream: %v", err)
		}
		rawStorage, ok := a.clientMocks.Load(uint64(0))
		if !ok {
			t.Fatal("storage missing after StoreMocksStream")
		}
		st := rawStorage.(*ClientMockStorage)
		if st.diskMocks == nil {
			t.Fatal("expected diskMocks != nil")
		}
		if got := st.diskMocks.ResidentBytes(); got > wantCap {
			t.Fatalf("StoreMocksStream diskMocks.ResidentBytes() = %d, want <= %d", got, wantCap)
		}
		if got := st.diskMocks.DiskBytes(); got == 0 {
			t.Fatalf("StoreMocksStream diskMocks.DiskBytes() = 0, want > 0 once scaled budget %d is exceeded", wantCap)
		}
	})
}

// TestStoreMocksBatch_SpillErrorFailsOpen proves that a batchResponseSpiller
// create/write error (e.g. unwritable TMPDIR) logs a single non-fatal Warn,
// disables further batch spilling for that batch, keeps the mock responses
// intact in memory, and lets StoreMocksBatch and CommitStoreMocks succeed.
func TestStoreMocksBatch_SpillErrorFailsOpen(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 15, 13, 30, 0, 0, time.UTC)
	const oversizedBytes = 9 << 20 // > 8 MiB batchSpillThresholdBytes

	t.Run("unwritable_tmpdir_before_batch", func(t *testing.T) {
		a, _ := newOOMTestAgent(t, true)
		core, logs := observer.New(zapcore.WarnLevel)
		a.logger = zap.New(core)

		var spills atomic.Int64
		setBatchSpillHooks(t, func(int, *models.Mock, *batchResponseSpiller) {
			spills.Add(1)
		}, nil)

		id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
			FilteredCount:   0,
			UnfilteredCount: 3,
		})
		if err != nil {
			t.Fatalf("BeginStoreMocks: %v", err)
		}

		// Break TMPDIR after BeginStoreMocks so DiskMocks stays active while
		// batchResponseSpiller.spill hits a real os.CreateTemp failure.
		t.Setenv("TMPDIR", "/nonexistent/keploy-unwritable")

		mocks := []*models.Mock{
			makeLargeMongoMock("failopen-big-0", models.LifetimeSession, base, oversizedBytes),
			makeLargeMongoMock("failopen-big-1", models.LifetimeSession, base.Add(time.Millisecond), oversizedBytes),
			makeLargeMongoMock("failopen-small-2", models.LifetimeSession, base.Add(2*time.Millisecond), 1024),
		}
		hdr, dec := encodeBatch(t, 0, mocks)
		resp, err := a.StoreMocksBatch(ctx, id, 0, hdr, dec)
		if err != nil || !resp.IsSuccess || resp.Ingested != 3 {
			t.Fatalf("StoreMocksBatch failed instead of failing open: resp=%+v err=%v", resp, err)
		}
		if got := spills.Load(); got != 0 {
			t.Fatalf("expected 0 successful batch spills under unwritable TMPDIR, got %d", got)
		}

		var warnCount int
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "batch response spill unavailable") {
				warnCount++
			}
		}
		if warnCount != 1 {
			t.Fatalf("expected exactly 1 batch spill Warn (no spam across 2 oversized mocks), got %d", warnCount)
		}

		if err := a.CommitStoreMocks(ctx, id); err != nil {
			t.Fatalf("CommitStoreMocks: %v", err)
		}
		rawStorage, ok := a.clientMocks.Load(uint64(0))
		if !ok {
			t.Fatal("storage missing after commit")
		}
		st := rawStorage.(*ClientMockStorage)
		if st.unfilteredDisk == nil {
			t.Fatal("expected unfilteredDisk != nil")
		}
		for _, name := range []string{"failopen-big-0", "failopen-big-1"} {
			got, err := st.unfilteredDisk.LoadByNames([]string{name})
			if err != nil || len(got) != 1 {
				t.Fatalf("LoadByNames(%s): len=%d err=%v", name, len(got), err)
			}
			if err := got[0].HydrateResponse(); err != nil {
				t.Fatalf("HydrateResponse(%s): %v", name, err)
			}
			if len(got[0].Spec.MongoResponses) != 1 {
				t.Fatalf("%s responses = %d, want 1", name, len(got[0].Spec.MongoResponses))
			}
			opMsg, ok := got[0].Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
			if !ok || len(opMsg.Sections) != 1 || len(opMsg.Sections[0]) < oversizedBytes {
				t.Fatalf("%s hydrated payload corrupted: ok=%v", name, ok)
			}
		}
	})

	t.Run("unwritable_tmpdir_from_start", func(t *testing.T) {
		t.Setenv("TMPDIR", "/nonexistent/keploy-unwritable")
		a, _ := newOOMTestAgent(t, true)
		core, logs := observer.New(zapcore.WarnLevel)
		a.logger = zap.New(core)

		id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
			FilteredCount:   0,
			UnfilteredCount: 2,
		})
		if err != nil {
			t.Fatalf("BeginStoreMocks: %v", err)
		}
		mocks := []*models.Mock{
			makeLargeMongoMock("failopen-resident-0", models.LifetimeSession, base, oversizedBytes),
			makeLargeMongoMock("failopen-resident-1", models.LifetimeSession, base.Add(time.Millisecond), 1024),
		}
		hdr, dec := encodeBatch(t, 0, mocks)
		resp, err := a.StoreMocksBatch(ctx, id, 0, hdr, dec)
		if err != nil || !resp.IsSuccess || resp.Ingested != 2 {
			t.Fatalf("StoreMocksBatch failed instead of failing open: resp=%+v err=%v", resp, err)
		}
		if err := a.CommitStoreMocks(ctx, id); err != nil {
			t.Fatalf("CommitStoreMocks: %v", err)
		}

		rawStorage, ok := a.clientMocks.Load(uint64(0))
		if !ok {
			t.Fatal("storage missing after commit")
		}
		st := rawStorage.(*ClientMockStorage)
		if len(st.unfiltered) != 2 {
			t.Fatalf("expected 2 resident unfiltered mocks when TMPDIR unwritable, got %d", len(st.unfiltered))
		}
		if len(st.unfiltered[0].Spec.MongoResponses) != 1 {
			t.Fatalf("resident mock 0 lost MongoResponses on spill failure")
		}
		opMsg, ok := st.unfiltered[0].Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
		if !ok || len(opMsg.Sections) != 1 || len(opMsg.Sections[0]) < oversizedBytes {
			t.Fatalf("resident mock 0 payload corrupted: ok=%v", ok)
		}
		var sawBatchWarn bool
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "batch response spill unavailable") {
				sawBatchWarn = true
			}
		}
		if !sawBatchWarn {
			t.Fatal("expected Warn log for batch response spill failure")
		}
	})

	t.Run("write_error_keeps_mock_intact_and_disables_spiller", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "closed-spiller-*.gob")
		if err != nil {
			t.Fatalf("CreateTemp: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		sp := &batchResponseSpiller{f: f}
		m := makeLargeMongoMock("write-err-mock", models.LifetimeSession, base, 16*1024)
		if _, err := sp.spill(m); err == nil {
			t.Fatal("expected error writing to closed spill file, got nil")
		}
		if !sp.disabled {
			t.Fatal("expected spiller.disabled == true after write error")
		}
		if len(m.Spec.MongoResponses) != 1 {
			t.Fatalf("expected mock MongoResponses to stay intact on write error, got %d", len(m.Spec.MongoResponses))
		}
	})
}

// TestStoreMocksBatch_SkipsSpillOnLastMock proves StoreMocksBatch avoids
// pointless temp-file spilling on the final mock in a batch (nothing remains
// to decode), while still spilling an oversized non-final mock.
func TestStoreMocksBatch_SkipsSpillOnLastMock(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	const oversizedBytes = 9 << 20 // > 8 MiB batchSpillThresholdBytes

	runCase := func(t *testing.T, mocks []*models.Mock, wantBatchSpills int64, wantDiskSpills int) {
		t.Helper()
		a, _ := newOOMTestAgent(t, true)
		var spills atomic.Int64
		setBatchSpillHooks(t, func(int, *models.Mock, *batchResponseSpiller) {
			spills.Add(1)
		}, nil)

		id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
			FilteredCount:   0,
			UnfilteredCount: len(mocks),
		})
		if err != nil {
			t.Fatalf("BeginStoreMocks: %v", err)
		}
		hdr, dec := encodeBatch(t, 0, mocks)
		resp, err := a.StoreMocksBatch(ctx, id, 0, hdr, dec)
		if err != nil || !resp.IsSuccess || resp.Ingested != len(mocks) {
			t.Fatalf("StoreMocksBatch: resp=%+v err=%v", resp, err)
		}
		if got := spills.Load(); got != wantBatchSpills {
			t.Fatalf("batch spills = %d, want %d", got, wantBatchSpills)
		}
		if err := a.CommitStoreMocks(ctx, id); err != nil {
			t.Fatalf("CommitStoreMocks: %v", err)
		}
		rawStorage, ok := a.clientMocks.Load(uint64(0))
		if !ok {
			t.Fatal("storage missing after commit")
		}
		st := rawStorage.(*ClientMockStorage)
		if st.unfilteredDisk == nil {
			t.Fatal("expected unfilteredDisk != nil")
		}
		if got := st.unfilteredDisk.SpilledResponses(); got != wantDiskSpills {
			t.Fatalf("unfilteredDisk.SpilledResponses() = %d, want %d", got, wantDiskSpills)
		}
		for _, m := range mocks {
			got, err := st.unfilteredDisk.LoadByNames([]string{m.Name})
			if err != nil || len(got) != 1 {
				t.Fatalf("LoadByNames(%s): len=%d err=%v", m.Name, len(got), err)
			}
			if err := got[0].HydrateResponse(); err != nil {
				t.Fatalf("HydrateResponse(%s): %v", m.Name, err)
			}
			if len(got[0].Spec.MongoResponses) != 1 {
				t.Fatalf("%s hydrated responses = %d, want 1", m.Name, len(got[0].Spec.MongoResponses))
			}
		}
	}

	t.Run("single_oversized_mock_skips_spill", func(t *testing.T) {
		runCase(t, []*models.Mock{
			makeLargeMongoMock("single-big-0", models.LifetimeSession, base, oversizedBytes),
		}, 0, 1)
	})

	t.Run("two_mocks_first_oversized_spills", func(t *testing.T) {
		runCase(t, []*models.Mock{
			makeLargeMongoMock("two-big-0", models.LifetimeSession, base, oversizedBytes),
			makeLargeMongoMock("two-small-1", models.LifetimeSession, base.Add(time.Millisecond), 1024),
		}, 1, 1)
	})

	t.Run("two_oversized_mocks_only_first_spills", func(t *testing.T) {
		runCase(t, []*models.Mock{
			makeLargeMongoMock("both-big-0", models.LifetimeSession, base, oversizedBytes),
			makeLargeMongoMock("both-big-1", models.LifetimeSession, base.Add(time.Millisecond), oversizedBytes),
		}, 1, 2)
	})
}

// TestStoreMocks_FullDiskFallbackBothRoutesAndStores proves that when /tmp runs
// out of space (either from the first write or after partial flushes), both
// upload routes (StoreMocksStream and BeginStoreMocks/StoreMocksBatch/
// CommitStoreMocks) and both on-disk stores (per-test diskMocks and
// unfilteredDisk) fail open into memory up to the legacy fallback cap and serve
// every mock back intact without failing commit.
func TestStoreMocks_FullDiskFallbackBothRoutesAndStores(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)

	makeMocks := func(prefix string, lt models.Lifetime, n int) []*models.Mock {
		out := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("%s-%04d", prefix, i),
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"name": "Http",
						"type": "HTTP_CLIENT",
					},
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    fmt.Sprintf("http://api.local/%s/%d", prefix, i),
						Header: map[string]string{"Host": "api.local"},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       fmt.Sprintf(`{"k":"%s-%04d","pad":"%s"}`, prefix, i, strings.Repeat("a", 1024)),
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
			if lt == models.LifetimePerTest {
				m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			} else {
				m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
			}
			out[i] = m
		}
		return out
	}

	verifyStore := func(t *testing.T, dm *proxyPkg.DiskMocks, want []*models.Mock) {
		t.Helper()
		if dm == nil {
			t.Fatal("expected non-nil DiskMocks store")
		}
		if dm.Len() != len(want) {
			t.Fatalf("store Len() = %d, want %d", dm.Len(), len(want))
		}
		for _, idx := range []int{0, 1, len(want) / 2, len(want) - 2, len(want) - 1} {
			m := want[idx]
			got, err := dm.LoadByNames([]string{m.Name})
			if err != nil || len(got) != 1 {
				t.Fatalf("LoadByNames(%s): len=%d err=%v", m.Name, len(got), err)
			}
			if err := got[0].HydrateResponse(); err != nil {
				t.Fatalf("HydrateResponse(%s): %v", m.Name, err)
			}
			if got[0].Spec.HTTPResp == nil || got[0].Spec.HTTPResp.Body != m.Spec.HTTPResp.Body {
				t.Fatalf("mock %s body mismatch after full-disk fallback", m.Name)
			}
		}
	}

	scenarios := []struct {
		name         string
		failAfterOff int64 // 0 = full from first write; >0 = full after partial flushes
	}{
		{name: "full_from_first_write", failAfterOff: 0},
		{name: "full_after_partial_flushes", failAfterOff: 256 << 10},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			restore := proxyPkg.SetDiskMocksWriteFilterForTesting(func(off int64, _ int) error {
				if off >= sc.failAfterOff {
					return errors.New("no space left on device")
				}
				return nil
			})
			defer restore()

			// ~1.4 MiB each (> 512 KiB / 256 KiB normal cap, > 256 KiB write buffer,
			// well inside 64 MiB / 8 MiB fallback caps).
			filtered := makeMocks("pt", models.LifetimePerTest, 1100)
			unfiltered := makeMocks("unf", models.LifetimeSession, 1100)

			t.Run("BeginStoreMocks_Batch_Commit", func(t *testing.T) {
				a, _ := newOOMTestAgent(t, true)
				id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
					FilteredCount:   len(filtered),
					UnfilteredCount: len(unfiltered),
				})
				if err != nil {
					t.Fatalf("BeginStoreMocks: %v", err)
				}
				all := append(append([]*models.Mock(nil), filtered...), unfiltered...)
				const batchSize = 250
				seq := 0
				for start := 0; start < len(all); start += batchSize {
					end := start + batchSize
					if end > len(all) {
						end = len(all)
					}
					hdr, dec := encodeBatch(t, seq, all[start:end])
					if _, err := a.StoreMocksBatch(ctx, id, seq, hdr, dec); err != nil {
						t.Fatalf("StoreMocksBatch(%d): %v", seq, err)
					}
					seq++
				}
				if err := a.CommitStoreMocks(ctx, id); err != nil {
					t.Fatalf("CommitStoreMocks on full disk failed: %v", err)
				}
				rawStorage, ok := a.clientMocks.Load(uint64(0))
				if !ok {
					t.Fatal("storage missing after CommitStoreMocks")
				}
				st := rawStorage.(*ClientMockStorage)
				verifyStore(t, st.diskMocks, filtered)
				verifyStore(t, st.unfilteredDisk, unfiltered)
				if sc.failAfterOff == 0 {
					if st.diskMocks.DiskBytes() != 0 || st.unfilteredDisk.DiskBytes() != 0 {
						t.Fatalf("expected 0 DiskBytes when disk full from byte 0, got pt=%d unf=%d",
							st.diskMocks.DiskBytes(), st.unfilteredDisk.DiskBytes())
					}
				} else {
					if st.diskMocks.DiskBytes() == 0 || st.unfilteredDisk.DiskBytes() == 0 {
						t.Fatalf("expected >0 DiskBytes after partial flushes, got pt=%d unf=%d",
							st.diskMocks.DiskBytes(), st.unfilteredDisk.DiskBytes())
					}
				}
			})

			t.Run("StoreMocksStream", func(t *testing.T) {
				a, _ := newOOMTestAgent(t, true)
				var buf bytes.Buffer
				enc := gob.NewEncoder(&buf)
				for _, m := range filtered {
					if err := enc.Encode(m); err != nil {
						t.Fatalf("encode filtered: %v", err)
					}
				}
				for _, m := range unfiltered {
					if err := enc.Encode(m); err != nil {
						t.Fatalf("encode unfiltered: %v", err)
					}
				}
				hdr := models.MockStreamHeader{
					FilteredCount:   len(filtered),
					UnfilteredCount: len(unfiltered),
				}
				if err := a.StoreMocksStream(ctx, hdr, gob.NewDecoder(&buf)); err != nil {
					t.Fatalf("StoreMocksStream on full disk failed: %v", err)
				}
				rawStorage, ok := a.clientMocks.Load(uint64(0))
				if !ok {
					t.Fatal("storage missing after StoreMocksStream")
				}
				st := rawStorage.(*ClientMockStorage)
				verifyStore(t, st.diskMocks, filtered)
				verifyStore(t, st.unfilteredDisk, unfiltered)
			})
		})
	}
}
