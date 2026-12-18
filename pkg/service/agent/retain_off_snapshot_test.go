package agent

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestLoadUnfilteredSnapshot_SingleDecodeNoLeak verifies that multiple
// retain-off stagings against an unchanged unfilteredDisk decode LoadAll()
// once, and per-test IsFiltered, consume, and HydrateResponse mutations on
// ShallowCopies never leak from test N into test N+1.
func TestLoadUnfilteredSnapshot_SingleDecodeNoLeak(t *testing.T) {
	dm, err := proxyPkg.NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	bigBody := strings.Repeat("A", 2*1024*1024)
	httpMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "http-session-big",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
			ResTimestampMock: time.Date(2026, 12, 14, 12, 0, 0, 1000, time.UTC),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/big"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: bigBody},
		},
	}
	httpMock.TestModeInfo.Lifetime = models.LifetimeSession
	httpMock.TestModeInfo.LifetimeDerived = true
	if err := dm.Add(httpMock); err != nil {
		t.Fatalf("Add: %v", err)
	}

	storage := &ClientMockStorage{
		unfilteredDisk: dm,
		keptGen:        7,
	}

	snap1, err := storage.loadUnfilteredSnapshot(7, dm)
	if err != nil {
		t.Fatalf("first loadUnfilteredSnapshot: %v", err)
	}
	if len(snap1) != 1 || !snap1[0].HasSpilledResponse() {
		t.Fatalf("expected 1 spilled mock in snapshot, got len=%d", len(snap1))
	}

	// Simulate test N: ShallowCopy (unfOwned=false), flip IsFiltered, mark used,
	// and hydrate the spilled response on the test's copy.
	testN := snap1[0].ShallowCopy()
	testN.TestModeInfo.IsFiltered = true
	if err := testN.HydrateResponse(); err != nil {
		t.Fatalf("testN.HydrateResponse: %v", err)
	}
	if testN.Spec.HTTPResp == nil || len(testN.Spec.HTTPResp.Body) != len(bigBody) {
		t.Fatal("expected hydrated body on testN copy")
	}

	// Simulate test N+1..N+10: snapshot is reused without re-decoding disk, and
	// none of test N's IsFiltered/hydrate changes leaked into the snapshot.
	for i := 0; i < 10; i++ {
		snapNext, err := storage.loadUnfilteredSnapshot(7, dm)
		if err != nil {
			t.Fatalf("loadUnfilteredSnapshot #%d: %v", i+2, err)
		}
		if snapNext[0].TestModeInfo.IsFiltered {
			t.Fatalf("IsFiltered=true from test N leaked into test N+%d", i+1)
		}
		if snapNext[0].Spec.HTTPResp != nil {
			t.Fatalf("HydrateResponse from test N mutated cached snapshot in test N+%d", i+1)
		}
	}
	if loads := storage.decodedUnfLoads.Load(); loads != 1 {
		t.Fatalf("expected exactly 1 disk LoadAll decode across 11 retain-off stagings, got %d", loads)
	}

	// keptGen bump must invalidate and re-decode once.
	if _, err := storage.loadUnfilteredSnapshot(8, dm); err != nil {
		t.Fatalf("loadUnfilteredSnapshot(gen=8): %v", err)
	}
	if loads := storage.decodedUnfLoads.Load(); loads != 2 {
		t.Fatalf("expected keptGen bump to re-decode once (total=2), got %d", loads)
	}
}

// TestMocksForParamsWithRetain_SnapshotImmutabilityAndPromotedBypass exercises
// mocksForParamsWithRetain directly against an on-disk unfiltered store to
// verify:
//  1. When the cached decoded snapshot is reused, unfOwned=false keeps the
//     cached snapshot immutable across consecutive retain-off stagings (no
//     IsFiltered or HydrateResponse leak into storage.decodedUnf).
//  2. When lax timestamp filtering produces promotedToSession mocks, snapshot
//     caching is bypassed and unfilteredDisk.LoadAll() is read directly.
func TestMocksForParamsWithRetain_SnapshotImmutabilityAndPromotedBypass(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	newUnfDisk := func(t *testing.T) *proxyPkg.DiskMocks {
		t.Helper()
		dm, err := proxyPkg.NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = dm.Close() })
		bigBody := strings.Repeat("B", 2*1024*1024)
		sess := &models.Mock{
			Version: models.GetVersion(),
			Name:    "http-session-big",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/big"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: bigBody},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
		}
		if err := dm.Add(sess); err != nil {
			t.Fatalf("Add: %v", err)
		}
		return dm
	}

	t.Run("cached snapshot stays immutable across retain-off stagings", func(t *testing.T) {
		dm := newUnfDisk(t)
		st := &ClientMockStorage{
			id:             1,
			unfilteredDisk: dm,
			keptGen:        1,
		}
		a := &Agent{
			logger: zap.NewNop(),
			config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
		}
		a.clientMocks.Store(uint64(0), st)

		// First retain-off mapping staging selects http-session-big (IsFiltered=true).
		_, unf1, _, err := a.mocksForParamsWithRetain(ctx, models.MockFilterParams{
			AfterTime:       models.BaseTime,
			BeforeTime:      base.Add(time.Minute),
			UseMappingBased: true,
			MockMapping:     []string{"http-session-big"},
		}, false, false, false)
		if err != nil || len(unf1) != 1 {
			t.Fatalf("first mocksForParamsWithRetain: len=%d err=%v", len(unf1), err)
		}
		if !unf1[0].TestModeInfo.IsFiltered {
			t.Fatal("first staging: expected http-session-big IsFiltered=true")
		}
		if err := unf1[0].HydrateResponse(); err != nil {
			t.Fatalf("first staging HydrateResponse: %v", err)
		}

		// Cached snapshot must remain unmutated (IsFiltered=false, still spilled).
		st.decodedUnfMu.Lock()
		cached := st.decodedUnf
		st.decodedUnfMu.Unlock()
		if len(cached) != 1 {
			t.Fatalf("expected 1 cached snapshot mock, got %d", len(cached))
		}
		if cached[0] == unf1[0] {
			t.Fatal("mocksForParamsWithRetain handed out the cached snapshot pointer directly instead of ShallowCopy")
		}
		if cached[0].TestModeInfo.IsFiltered {
			t.Fatal("IsFiltered=true mutated cached snapshot in place")
		}
		if cached[0].Spec.HTTPResp != nil {
			t.Fatal("HydrateResponse mutated cached snapshot in place")
		}

		// Second retain-off mapping staging does NOT map http-session-big: must
		// reuse the cached snapshot (still 1 decode) and yield a fresh spilled
		// copy with IsFiltered=false.
		_, unf2, _, err := a.mocksForParamsWithRetain(ctx, models.MockFilterParams{
			AfterTime:       models.BaseTime,
			BeforeTime:      base.Add(time.Minute),
			UseMappingBased: true,
			MockMapping:     []string{"unrelated-mock"},
		}, false, false, false)
		if err != nil || len(unf2) != 1 {
			t.Fatalf("second mocksForParamsWithRetain: len=%d err=%v", len(unf2), err)
		}
		if st.decodedUnfLoads.Load() != 1 {
			t.Fatalf("decodedUnfLoads = %d, want 1", st.decodedUnfLoads.Load())
		}
		if unf2[0].TestModeInfo.IsFiltered || !unf2[0].HasSpilledResponse() || unf2[0].Spec.HTTPResp != nil {
			t.Fatalf("second staging saw leaked mutation: IsFiltered=%v spilled=%v respNil=%v",
				unf2[0].TestModeInfo.IsFiltered, unf2[0].HasSpilledResponse(), unf2[0].Spec.HTTPResp == nil)
		}
	})

	t.Run("lax promotedToSession bypasses snapshot cache", func(t *testing.T) {
		dm := newUnfDisk(t)
		// Out-of-window per-test mock is lax-promoted into promotedToSession
		// when UseMappingBased=false and StrictMockWindow=false.
		outOfWindow := &models.Mock{
			Version: models.GetVersion(),
			Name:    "per-test-out-of-window",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: base.Add(-10 * time.Second),
				ResTimestampMock: base.Add(-9 * time.Second),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/fixture"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
		st := &ClientMockStorage{
			id:             2,
			filtered:       []*models.Mock{outOfWindow},
			unfilteredDisk: dm,
			keptGen:        1,
		}
		a := &Agent{
			logger: zap.NewNop(),
			config: &config.Config{
				Agent: config.Agent{Mode: models.MODE_TEST},
				Test:  config.Test{StrictMockWindow: false},
			},
		}
		a.clientMocks.Store(uint64(0), st)

		_, unf, _, err := a.mocksForParamsWithRetain(ctx, models.MockFilterParams{
			AfterTime:        base.Add(5 * time.Second),
			BeforeTime:       base.Add(15 * time.Second),
			UseMappingBased:  false,
			StrictMockWindow: false,
		}, false, false, false)
		if err != nil {
			t.Fatalf("mocksForParamsWithRetain: %v", err)
		}
		if len(unf) != 2 {
			t.Fatalf("expected 2 unfiltered mocks (1 disk + 1 lax-promoted), got %d", len(unf))
		}
		if loads := st.decodedUnfLoads.Load(); loads != 0 {
			t.Fatalf("expected snapshot cache to be bypassed when promotedToSession is non-empty, got decodedUnfLoads=%d", loads)
		}
		st.decodedUnfMu.Lock()
		cached := st.decodedUnf
		st.decodedUnfMu.Unlock()
		if cached != nil {
			t.Fatal("expected decodedUnf snapshot to remain nil when promotedToSession is non-empty")
		}
	})
}

// TestBackgroundRecordingsOf_PreservesHTTP2ResponseForServing verifies that
// named worker: HTTP/2 background polls keep their non-nil HTTP2Resp intact so
// HTTP/2 backgroundServe continues answering polls cleanly.
func TestBackgroundRecordingsOf_PreservesHTTP2ResponseForServing(t *testing.T) {
	ts := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	h2Poll := &models.Mock{
		Version: models.GetVersion(),
		Name:    "worker-h2-vault-refresh",
		Kind:    models.HTTP2,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTP2Req:         &models.HTTP2Req{Method: models.Method("GET"), URL: "/v1/auth/token/renew-self", Authority: "vault:8200"},
			HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: `{"auth":{"client_token":"tok"}}`},
		},
	}

	recs, err := backgroundRecordingsOf([]string{"worker-h2-vault-refresh"}, nil, [][]*models.Mock{{h2Poll}})
	if err != nil {
		t.Fatalf("backgroundRecordingsOf: %v", err)
	}
	if len(recs) != 1 || recs[0].Mock == nil {
		t.Fatalf("expected 1 background recording, got %d", len(recs))
	}
	if recs[0].Mock.Spec.HTTP2Resp == nil || recs[0].Mock.Spec.HTTP2Resp.Body != `{"auth":{"client_token":"tok"}}` {
		t.Fatalf("HTTP/2 worker: recording lost its HTTP2Resp: %+v", recs[0].Mock.Spec.HTTP2Resp)
	}
}

// TestStoreMocksBatch_SpilledCuratedBackgroundRestoredUnderWorkerScope proves
// that a curated-background read-only session mock promoted via
// ServeWorkerScopeAsSession survives BOTH per-batch response spilling/restore
// in StoreMocksBatch and on-disk unfilteredDisk spilling/hydration, preserving
// IsSessionMapped, keploy_curated_readonly metadata, and its full Mongo
// response payload under mapping-mode worker scope in default and proven modes.
func TestStoreMocksBatch_SpilledCuratedBackgroundRestoredUnderWorkerScope(t *testing.T) {
	const count = 4
	const payloadBytes = 3 << 20 // 12 MiB total > 8 MiB batchSpillThresholdBytes
	base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "default", proven: ""},
		{name: "proven", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			ctx := context.Background()

			raw := make([]*models.Mock, 0, count)
			curatedNames := make([]string, 0, count)
			expectedSections := make(map[string]string, count)
			for i := 0; i < count; i++ {
				name := fmt.Sprintf("curated-batch-mongo-%d", i)
				curatedNames = append(curatedNames, name)
				section := fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"%s","payload":"%s"}],"id":0,"ns":"app.flags"},"ok":1} }`,
					name, strings.Repeat(fmt.Sprintf("%d", i), payloadBytes))
				expectedSections[name] = section
				mk := &models.Mock{
					Version: models.GetVersion(),
					Name:    name,
					Kind:    models.Mongo,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                            "mocks",
							models.MetadataCuratedReadOnlyKey: "true",
						},
						MongoRequests: []models.MongoRequest{{
							Header:  &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"flags","$db":"app"} }`}},
						}},
						MongoResponses: []models.MongoResponse{{
							Header:  &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{section}},
						}},
						ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
						ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{
						Lifetime:        models.LifetimePerTest,
						LifetimeDerived: true,
					},
				}
				raw = append(raw, mk)
			}

			remFiltered, promotedUnf := models.ServeWorkerScopeAsSession(raw, nil, nil, curatedNames)
			if len(remFiltered) != 0 || len(promotedUnf) != count {
				t.Fatalf("ServeWorkerScopeAsSession: filtered=%d unfiltered=%d, want 0/%d", len(remFiltered), len(promotedUnf), count)
			}

			a, _ := newOOMTestAgent(t, true)
			a.config.Agent.Mode = models.MODE_TEST
			var batchSpills atomic.Int64
			var spilledIdx2 atomic.Bool
			setBatchSpillHooks(t, func(idx int, m *models.Mock, _ *batchResponseSpiller) {
				batchSpills.Add(1)
				if idx == 2 && m.Name == "curated-batch-mongo-2" {
					spilledIdx2.Store(true)
				}
			}, nil)

			id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
				FilteredCount:   0,
				UnfilteredCount: count,
			})
			if err != nil {
				t.Fatalf("BeginStoreMocks: %v", err)
			}
			hdr, dec := encodeBatch(t, 0, promotedUnf)
			resp, err := a.StoreMocksBatch(ctx, id, 0, hdr, dec)
			if err != nil || !resp.IsSuccess || resp.Ingested != count {
				t.Fatalf("StoreMocksBatch: resp=%+v err=%v", resp, err)
			}
			if batchSpills.Load() < 1 || !spilledIdx2.Load() {
				t.Fatalf("expected oversized batch to spill curated-batch-mongo-2 (spills=%d idx2=%v)", batchSpills.Load(), spilledIdx2.Load())
			}
			if err := a.CommitStoreMocks(ctx, id); err != nil {
				t.Fatalf("CommitStoreMocks: %v", err)
			}

			rawStorage, ok := a.clientMocks.Load(uint64(0))
			if !ok {
				t.Fatal("storage missing after CommitStoreMocks")
			}
			st := rawStorage.(*ClientMockStorage)
			if st.unfilteredDisk == nil || st.unfilteredDisk.SpilledResponses() != count {
				t.Fatalf("unfilteredDisk spilled=%d, want %d", st.unfilteredDisk.SpilledResponses(), count)
			}

			_, unf, _, err := a.mocksForParamsWithRetain(ctx, models.MockFilterParams{
				AfterTime:       models.BaseTime,
				BeforeTime:      base.Add(time.Minute),
				UseMappingBased: true,
				MockMapping:     []string{"unrelated-test-mock"},
			}, false, false, false)
			if err != nil {
				t.Fatalf("mocksForParamsWithRetain: %v", err)
			}
			if len(unf) != count {
				t.Fatalf("expected all %d session-mapped curated mocks visible in mapping mode, got %d", count, len(unf))
			}

			var target *models.Mock
			for _, mk := range unf {
				if mk.Name == "curated-batch-mongo-2" {
					target = mk
					break
				}
			}
			if target == nil {
				t.Fatal("curated-batch-mongo-2 missing from mapping-mode unfiltered tier")
			}
			if !target.HasSpilledResponse() || !target.TestModeInfo.IsSessionMapped || !target.TestModeInfo.IsFiltered {
				t.Fatalf("curated-batch-mongo-2 bad pre-hydrate state: spilled=%v sessionMapped=%v filtered=%v",
					target.HasSpilledResponse(), target.TestModeInfo.IsSessionMapped, target.TestModeInfo.IsFiltered)
			}

			cp := target.ShallowCopy()
			if err := cp.HydrateResponse(); err != nil {
				t.Fatalf("HydrateResponse: %v", err)
			}
			if cp.HasSpilledResponse() {
				t.Fatal("expected HasSpilledResponse=false after HydrateResponse")
			}
			if !cp.TestModeInfo.IsSessionMapped || cp.TestModeInfo.Lifetime != models.LifetimeSession {
				t.Fatalf("post-hydrate worker-scope flags lost: IsSessionMapped=%v Lifetime=%v",
					cp.TestModeInfo.IsSessionMapped, cp.TestModeInfo.Lifetime)
			}
			if cp.Spec.Metadata[models.MetadataCuratedReadOnlyKey] != "true" || !models.CanServeCuratedAsSession(cp) {
				t.Fatal("post-hydrate curated read-only guard metadata lost")
			}
			if len(cp.Spec.MongoResponses) != 1 {
				t.Fatalf("expected 1 hydrated MongoResponse, got %d", len(cp.Spec.MongoResponses))
			}
			opMsg, ok := cp.Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
			if !ok || len(opMsg.Sections) != 1 || opMsg.Sections[0] != expectedSections["curated-batch-mongo-2"] {
				t.Fatalf("restored Mongo payload mismatch after batch+disk spill (ok=%v)", ok)
			}
			if !target.HasSpilledResponse() || len(target.Spec.MongoResponses) != 0 {
				t.Fatal("hydrating a ShallowCopy must not mutate the pooled spilled mock")
			}
		})
	}
}

// BenchmarkBackgroundRecordingsOf_200Workers measures replay-start load cost
// with 200 plain worker: entries vs 0 entries.
func BenchmarkBackgroundRecordingsOf_200Workers(b *testing.B) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mocks := make([]*models.Mock, 1000)
	workerNames := make([]string, 0, 200)
	for i := 0; i < 1000; i++ {
		n := fmt.Sprintf("mock-%d", i)
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Name:    n,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("/poll/%d", i%20)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
		}
		if i < 200 {
			workerNames = append(workerNames, n)
		}
	}

	for _, tc := range []struct {
		name  string
		names []string
	}{
		{name: "workers=0", names: nil},
		{name: "workers=200", names: workerNames},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, err := backgroundRecordingsOf(tc.names, nil, [][]*models.Mock{mocks})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
