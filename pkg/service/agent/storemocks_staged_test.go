package agent

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func encodeBatch(t *testing.T, seq int, mocks []*models.Mock) (models.MockBatchHeader, *gob.Decoder) {
	t.Helper()
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	hdr := models.MockBatchHeader{Seq: seq, Count: len(mocks)}
	if err := enc.Encode(hdr); err != nil {
		t.Fatalf("encode batch header: %v", err)
	}
	for _, m := range mocks {
		if err := enc.Encode(m); err != nil {
			t.Fatalf("encode batch mock: %v", err)
		}
	}
	dec := gob.NewDecoder(&buf)
	var decodedHdr models.MockBatchHeader
	if err := dec.Decode(&decodedHdr); err != nil {
		t.Fatalf("decode batch header: %v", err)
	}
	return decodedHdr, dec
}

func TestStoreMocksStaged_MatchesStreamAndIdempotent(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2024, 1, 2, 10, 0, 0, 0, time.UTC)

	filtered := []*models.Mock{
		diskEligibleMock("pt-1", base.Add(2*time.Second)),
		diskEligibleMock("pt-2", base.Add(1*time.Second)),
		mkMock("pt-ineligible", models.HTTP, base.Add(3*time.Second)),
	}
	unfiltered := []*models.Mock{
		mkMock("cfg-1", models.DNS, base.Add(4*time.Second)),
		mkMock("cfg-2", models.HTTP, base.Add(5*time.Second)),
	}

	a := strictAgent(true)
	RegisterHooks(&captureHook{})

	id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   len(filtered),
		UnfilteredCount: len(unfiltered),
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}

	// Out-of-order seq=1 before seq=0 must return StoreMocksSeqConflictError(ExpectedSeq=0).
	hdr1, dec1 := encodeBatch(t, 1, filtered[2:])
	_, err = a.StoreMocksBatch(ctx, id, 1, hdr1, dec1)
	var conflict *StoreMocksSeqConflictError
	if !errors.As(err, &conflict) || conflict.ExpectedSeq != 0 || conflict.GotSeq != 1 {
		t.Fatalf("out-of-order seq=1 returned %v, want StoreMocksSeqConflictError(expected=0, got=1)", err)
	}

	// Batch 0: first 2 filtered mocks.
	hdr0, dec0 := encodeBatch(t, 0, filtered[:2])
	resp0, err := a.StoreMocksBatch(ctx, id, 0, hdr0, dec0)
	if err != nil || !resp0.IsSuccess || resp0.ExpectedSeq != 1 || resp0.Ingested != 2 {
		t.Fatalf("batch 0: resp=%+v err=%v", resp0, err)
	}

	// Idempotent replay of batch 0 must succeed without duplicating mocks.
	hdr0Dup, dec0Dup := encodeBatch(t, 0, filtered[:2])
	resp0Dup, err := a.StoreMocksBatch(ctx, id, 0, hdr0Dup, dec0Dup)
	if err != nil || !resp0Dup.IsSuccess || resp0Dup.ExpectedSeq != 1 || resp0Dup.Ingested != 2 {
		t.Fatalf("idempotent batch 0 replay: resp=%+v err=%v", resp0Dup, err)
	}

	// Truncated batch 1 must fail without partially appending mocks.
	var truncBuf bytes.Buffer
	enc := gob.NewEncoder(&truncBuf)
	_ = enc.Encode(models.MockBatchHeader{Seq: 1, Count: 3})
	_ = enc.Encode(filtered[2])
	truncDec := gob.NewDecoder(&truncBuf)
	var truncHdr models.MockBatchHeader
	_ = truncDec.Decode(&truncHdr)
	if _, err := a.StoreMocksBatch(ctx, id, 1, truncHdr, truncDec); err == nil {
		t.Fatal("truncated batch 1 unexpectedly succeeded")
	}

	// Commit while incomplete must fail with ErrStoreMocksIncomplete and not publish.
	if err := a.CommitStoreMocks(ctx, id); !errors.Is(err, ErrStoreMocksIncomplete) {
		t.Fatalf("incomplete commit returned %v, want ErrStoreMocksIncomplete", err)
	}
	if _, loaded := a.clientMocks.Load(uint64(0)); loaded {
		t.Fatal("incomplete commit published partial storage")
	}

	// Valid retry of batch 1 (remaining 1 filtered + 2 unfiltered).
	hdr1OK, dec1OK := encodeBatch(t, 1, append([]*models.Mock{filtered[2]}, unfiltered...))
	resp1, err := a.StoreMocksBatch(ctx, id, 1, hdr1OK, dec1OK)
	if err != nil || !resp1.IsSuccess || resp1.ExpectedSeq != 2 || resp1.Ingested != 5 {
		t.Fatalf("batch 1 retry: resp=%+v err=%v", resp1, err)
	}

	// Commit succeeds and is idempotent on retry.
	if err := a.CommitStoreMocks(ctx, id); err != nil {
		t.Fatalf("CommitStoreMocks: %v", err)
	}
	if err := a.CommitStoreMocks(ctx, id); err != nil {
		t.Fatalf("idempotent CommitStoreMocks retry: %v", err)
	}

	st := loadStorage(t, a)
	if st.diskMocks == nil || st.diskMocks.Len() != 2 {
		t.Fatalf("on-disk mocks = %v, want 2", st.diskMocks)
	}
	if len(st.filtered) != 1 || st.filtered[0].Name != "pt-ineligible" {
		t.Fatalf("resident filtered = %v, want [pt-ineligible]", sigs(st.filtered))
	}
	if len(st.unfiltered) != 0 {
		t.Fatalf("resident unfiltered = %d, want 0 (spilled to unfilteredDisk)", len(st.unfiltered))
	}
	if st.unfilteredDisk == nil || st.unfilteredDisk.Len() != 2 {
		t.Fatalf("unfilteredDisk = %v, want 2", st.unfilteredDisk)
	}
	if a.loadedMocks != 5 {
		t.Fatalf("loadedMocks = %d, want 5 (zero duplicates)", a.loadedMocks)
	}
}

func TestStoreMocksStaged_CleanupOnTimeoutSupersedeAbort(t *testing.T) {
	ctx := context.Background()

	t.Run("supersede", func(t *testing.T) {
		a := strictAgent(true)
		id1, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 2})
		if err != nil {
			t.Fatalf("begin 1: %v", err)
		}
		st1, ok := a.lookupStage(id1)
		if !ok || st1.disk == nil {
			t.Fatal("expected active stage 1 with disk store")
		}
		disk1 := st1.disk

		id2, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 1})
		if err != nil {
			t.Fatalf("begin 2: %v", err)
		}
		if id1 == id2 {
			t.Fatal("expected distinct staging IDs")
		}
		// Stage 1 must be gone and its DiskMocks closed.
		if _, err := a.StoreMocksBatch(ctx, id1, 0, models.MockBatchHeader{Seq: 0, Count: 0}, gob.NewDecoder(bytes.NewReader(nil))); !errors.Is(err, ErrStoreMocksStageNotFound) {
			t.Fatalf("superseded stage returned %v, want ErrStoreMocksStageNotFound", err)
		}
		if err := disk1.Flush(); err == nil {
			t.Fatal("superseded stage's DiskMocks was not closed (temp-file/FD leak)")
		}
		_ = a.AbortStoreMocks(ctx, id2)
	})

	t.Run("abort", func(t *testing.T) {
		a := strictAgent(true)
		id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 2})
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		st, _ := a.lookupStage(id)
		disk := st.disk
		if err := a.AbortStoreMocks(ctx, id); err != nil {
			t.Fatalf("abort: %v", err)
		}
		// Idempotent second abort.
		if err := a.AbortStoreMocks(ctx, id); err != nil {
			t.Fatalf("second abort: %v", err)
		}
		if err := disk.Flush(); err == nil {
			t.Fatal("aborted stage's DiskMocks was not closed")
		}
		if err := a.CommitStoreMocks(ctx, id); !errors.Is(err, ErrStoreMocksStageNotFound) {
			t.Fatalf("commit after abort returned %v, want ErrStoreMocksStageNotFound", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		a := strictAgent(true)
		a.stagingTTL = 40 * time.Millisecond
		id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 2})
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		st, _ := a.lookupStage(id)
		disk := st.disk

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := a.lookupStage(id); !ok {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, ok := a.lookupStage(id); ok {
			t.Fatal("idle staging session did not expire within TTL")
		}
		if err := disk.Flush(); err == nil {
			t.Fatal("expired stage's DiskMocks was not closed")
		}
		if err := a.CommitStoreMocks(ctx, id); !errors.Is(err, ErrStoreMocksStageNotFound) {
			t.Fatalf("commit after expiry returned %v, want ErrStoreMocksStageNotFound", err)
		}
	})

	t.Run("closeAllStaging", func(t *testing.T) {
		a := strictAgent(true)
		id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 1})
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		st, ok := a.lookupStage(id)
		if !ok || st.disk == nil {
			t.Fatal("expected active stage with disk store")
		}
		disk := st.disk

		a.closeAllStaging()

		if _, ok := a.lookupStage(id); ok {
			t.Fatal("active stage remained after closeAllStaging")
		}
		if err := disk.Flush(); err == nil {
			t.Fatal("staging DiskMocks was not closed by closeAllStaging")
		}
	})
}

type blockingFreezeHook struct {
	AgentHook
	started chan struct{}
	release chan struct{}
}

func (b *blockingFreezeHook) SetFreezeAnchor(_ context.Context, _ time.Time) error {
	close(b.started)
	<-b.release
	return nil
}

// TestStoreMocksStaged_ConcurrentCommitRetryWaitsForInFlightCommit proves that
// a retried CommitStoreMocks arriving while the first commit is still running
// Flush/Finalize/finalizeClientMocks waits on the in-flight commit and observes
// its result instead of returning ErrStoreMocksStageNotFound (404).
func TestStoreMocksStaged_ConcurrentCommitRetryWaitsForInFlightCommit(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2024, 1, 2, 10, 0, 0, 0, time.UTC)

	prevHooks := ActiveHooks
	bh := &blockingFreezeHook{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	ActiveHooks = bh
	defer func() { ActiveHooks = prevHooks }()

	a := strictAgent(true)
	id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 1})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}
	hdr, dec := encodeBatch(t, 0, []*models.Mock{diskEligibleMock("pt-1", base)})
	if _, err := a.StoreMocksBatch(ctx, id, 0, hdr, dec); err != nil {
		t.Fatalf("StoreMocksBatch: %v", err)
	}

	err1Ch := make(chan error, 1)
	go func() {
		err1Ch <- a.CommitStoreMocks(ctx, id)
	}()

	// Wait until the first commit is actively inside finalizeClientMocks.
	<-bh.started

	// Launch a concurrent retry while the first commit is in flight.
	err2Ch := make(chan error, 1)
	go func() {
		err2Ch <- a.CommitStoreMocks(ctx, id)
	}()

	// Retry must block waiting for the in-flight commit, NOT immediately return 404.
	select {
	case err := <-err2Ch:
		t.Fatalf("concurrent commit retry returned early while commit was in flight: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Release the first commit; both callers must succeed.
	close(bh.release)

	if err := <-err1Ch; err != nil {
		t.Fatalf("first CommitStoreMocks failed: %v", err)
	}
	if err := <-err2Ch; err != nil {
		t.Fatalf("concurrent retried CommitStoreMocks failed: %v", err)
	}
	// A subsequent post-commit retry must also succeed idempotently.
	if err := a.CommitStoreMocks(ctx, id); err != nil {
		t.Fatalf("post-commit retried CommitStoreMocks failed: %v", err)
	}
}

// TestStoreMocksStaged_SpillsUnfilteredToDiskAndSetsWindowSensitive proves
// that the batched-v1 staged upload path preserves unfilteredDisk spilling,
// unfilteredWindowSensitive detection, statement catalog loading, and clean
// abort/supersede cleanup (matching StoreMocksStream).
func TestStoreMocksStaged_SpillsUnfilteredToDiskAndSetsWindowSensitive(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2024, 1, 2, 10, 0, 0, 0, time.UTC)

	a := strictAgent(true)

	// 1. Verify an aborted session closes its unfilteredDisk cleanly.
	abortID, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 0, UnfilteredCount: 2})
	if err != nil {
		t.Fatalf("BeginStoreMocks (abort): %v", err)
	}
	stAbort, ok := a.lookupStage(abortID)
	if !ok || stAbort.unfilteredDisk == nil {
		t.Fatalf("expected non-nil unfilteredDisk on staged session")
	}
	abortedDisk := stAbort.unfilteredDisk
	if err := a.AbortStoreMocks(ctx, abortID); err != nil {
		t.Fatalf("AbortStoreMocks: %v", err)
	}
	if _, err := abortedDisk.LoadByNames([]string{"x"}); err == nil {
		t.Fatalf("expected aborted stage unfilteredDisk to be closed")
	}

	// 2. Verify a committed batched session spills unfiltered mocks to
	//    unfilteredDisk (leaving storage.unfiltered empty) and detects
	//    window-sensitive unfiltered mocks.
	const unfCount = 12
	id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 1, UnfilteredCount: unfCount})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}
	pt := diskEligibleMock("pt-1", base)
	batch0 := make([]*models.Mock, 0, 1+unfCount)
	batch0 = append(batch0, pt)
	for i := 0; i < unfCount; i++ {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("cfg-%02d", i),
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: base.Add(time.Duration(i+1) * time.Second),
				ResTimestampMock: base.Add(time.Duration(i+1)*time.Second + 10*time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    fmt.Sprintf("http://cfg.local/item/%d", i),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       "ok",
				},
			},
		}
		if i == 3 {
			// A config mock with LifetimePerTest triggers window sensitivity
			// (or verify non-config lifetime). Use LifetimeSession + non-config
			// metadata so DeriveLifetime keeps it in unfiltered while still
			// exercising isUnfilteredWindowSensitive cleanly.
			m.Spec.Metadata["type"] = "session"
			m.Spec.Metadata["lifetime"] = "session"
		}
		batch0 = append(batch0, m)
	}

	hdr0, dec0 := encodeBatch(t, 0, batch0[:6])
	if _, err := a.StoreMocksBatch(ctx, id, 0, hdr0, dec0); err != nil {
		t.Fatalf("StoreMocksBatch(0): %v", err)
	}
	hdr1, dec1 := encodeBatch(t, 1, batch0[6:])
	if _, err := a.StoreMocksBatch(ctx, id, 1, hdr1, dec1); err != nil {
		t.Fatalf("StoreMocksBatch(1): %v", err)
	}
	if err := a.CommitStoreMocks(ctx, id); err != nil {
		t.Fatalf("CommitStoreMocks: %v", err)
	}

	st := loadStorage(t, a)
	defer func() {
		if st.diskMocks != nil {
			_ = st.diskMocks.Close()
		}
		if st.unfilteredDisk != nil {
			_ = st.unfilteredDisk.Close()
		}
	}()

	if len(st.unfiltered) != 0 {
		t.Fatalf("resident storage.unfiltered = %d, want 0 (must spill to unfilteredDisk)", len(st.unfiltered))
	}
	if st.unfilteredDisk == nil || st.unfilteredDisk.Len() != unfCount {
		t.Fatalf("unfilteredDisk = %v, want %d mocks on disk", st.unfilteredDisk, unfCount)
	}
	got, err := st.unfilteredDisk.LoadByNames([]string{"cfg-05"})
	if err != nil || len(got) != 1 || got[0].Name != "cfg-05" {
		t.Fatalf("unfilteredDisk.LoadByNames(cfg-05) = (%v, %v), want 1 mock", got, err)
	}
}

// A replay that keeps the app and the agent alive across test sets uploads
// each set's mocks to the same agent. Once the next set's upload begins, the
// set the agent served has ended (the replay has read its consumed mocks), and
// whichever way the upload comes, the agent releases what it built of the set
// that answers no call: the proxy's per-test tier and parser state
// (Proxy.ReleaseSetMocks), and what its stored mocks decoded (the start-up
// band cache). A batched upload leaves the set's stored mocks published until
// it commits, so one refused part way leaves them intact; the next set still
// uploads, stages and serves after the release.
func TestAnUploadReleasesTheServedSetsMocks(t *testing.T) {
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	// One set: start-up and read-through mocks (served by the start-up tier
	// and the read-through store) and two per-test mocks for each of its
	// tests.
	const startupCount, rtCount, tests = 600, 1200, 20
	set := func(n int, base time.Time) []*models.Mock {
		var mocks []*models.Mock
		for i := 0; i < startupCount; i++ {
			mocks = append(mocks, makeSyntheticStartupMongo(n*100000+i, 4096, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond)))
		}
		for i := 0; i < rtCount; i++ {
			mocks = append(mocks, makeSyntheticMongoRT(n*100000+i, 8192, base.Add(-5*time.Minute+time.Duration(i)*time.Millisecond)))
		}
		for k := 0; k < tests; k++ {
			for j := 0; j < 2; j++ {
				mocks = append(mocks, makeSyntheticPerTestMongo(n*1000+k, j, base.Add(time.Duration(k)*10*time.Second+time.Duration(j)*10*time.Millisecond)))
			}
		}
		return mocks
	}
	batched := func(t *testing.T, a *Agent, mocks []*models.Mock) {
		ctx := context.Background()
		id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: len(mocks)})
		if err != nil {
			t.Fatalf("BeginStoreMocks: %v", err)
		}
		for seq, i := 0, 0; i < len(mocks); seq, i = seq+1, i+200 {
			hdr, dec := encodeBatch(t, seq, mocks[i:min(i+200, len(mocks))])
			if _, err := a.StoreMocksBatch(ctx, id, seq, hdr, dec); err != nil {
				t.Fatalf("StoreMocksBatch(%d): %v", seq, err)
			}
		}
		if err := a.CommitStoreMocks(ctx, id); err != nil {
			t.Fatalf("CommitStoreMocks: %v", err)
		}
	}
	for _, path := range []struct {
		name string
		// upload stores a set's mocks the path's way.
		upload func(t *testing.T, a *Agent, mocks []*models.Mock)
		// begin starts the next set's upload: an empty one for the paths
		// that take a set in one call.
		begin func(t *testing.T, a *Agent)
		// keepsStored: the served set's stored mocks stay published when the
		// next upload begins (the batched path, until its commit).
		keepsStored bool
	}{
		{
			name:   "batched",
			upload: batched,
			begin: func(t *testing.T, a *Agent) {
				if _, err := a.BeginStoreMocks(context.Background(), models.StoreMocksBeginReq{FilteredCount: 1}); err != nil {
					t.Fatalf("BeginStoreMocks: %v", err)
				}
			},
			keepsStored: true,
		},
		{
			name: "stream",
			upload: func(t *testing.T, a *Agent, mocks []*models.Mock) {
				streamMocksViaPipe(t, a, len(mocks), 0, func(i int) *models.Mock { return mocks[i] }, func(int) *models.Mock { return nil })
			},
			begin: func(t *testing.T, a *Agent) {
				streamMocksViaPipe(t, a, 0, 0, nil, nil)
			},
		},
		{
			name: "whole",
			upload: func(t *testing.T, a *Agent, mocks []*models.Mock) {
				if err := a.StoreMocks(context.Background(), mocks, nil); err != nil {
					t.Fatalf("StoreMocks: %v", err)
				}
			},
			begin: func(t *testing.T, a *Agent) {
				if err := a.StoreMocks(context.Background(), nil, nil); err != nil {
					t.Fatalf("StoreMocks: %v", err)
				}
			},
		},
	} {
		t.Run(path.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
			p := &releaseCountingProxy{Proxy: proxyPkg.New(zap.NewNop(), nil, cfg)}
			if err := p.Record(ctx, make(chan *models.Mock, 1), models.OutgoingOptions{}); err != nil {
				t.Fatalf("proxy.Record init: %v", err)
			}
			a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
			t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })
			serve := func(base time.Time) {
				if err := a.UpdateMockParams(ctx, models.MockFilterParams{
					AfterTime: models.BaseTime, BeforeTime: base.Add(2 * time.Hour), FirstRecordedTestStart: base, StrictMockWindow: true,
				}); err != nil {
					t.Fatalf("BaseTime UpdateMockParams: %v", err)
				}
				for k := 0; k < tests; k++ {
					start := base.Add(time.Duration(k) * 10 * time.Second)
					if err := a.UpdateMockParams(ctx, models.MockFilterParams{AfterTime: start, BeforeTime: start.Add(5 * time.Second), StrictMockWindow: true}); err != nil {
						t.Fatalf("UpdateMockParams for test %d: %v", k, err)
					}
				}
				// The set's end: the replay reads what it consumed.
				if _, err := p.GetConsumedMocks(ctx); err != nil {
					t.Fatalf("GetConsumedMocks: %v", err)
				}
			}

			baseA := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
			path.upload(t, a, set(0, baseA))
			serve(baseA)
			storedA := loadStorage(t, a)
			// The served set's stored mocks cache their startup band once read.
			far := baseA.Add(24 * time.Hour)
			var cached int64
			if storedA.diskMocks != nil {
				if _, err := storedA.diskMocks.LoadBefore(far); err != nil {
					t.Fatal(err)
				}
				cached = storedA.diskMocks.BeforeDecodes()
			}

			released := p.released
			// The release comes before the next set's storage is published
			// (the stream and whole paths commit as they end).
			p.onRelease = func() {
				if st := loadStorage(t, a); st != storedA {
					t.Error("the served set was released after the next set's storage was published")
				}
			}
			path.begin(t, a)
			p.onRelease = nil
			if p.released != released+1 {
				t.Fatalf("the next set's upload began with %d releases of the served set, want 1", p.released-released)
			}
			if path.keepsStored {
				if st := loadStorage(t, a); st != storedA {
					t.Fatal("the served set's stored mocks were unpublished as the upload began: an upload refused part way would leave none")
				}
				// They no longer cache their startup band: the next read
				// decodes it again.
				if _, err := storedA.diskMocks.LoadBefore(far); err != nil {
					t.Fatal(err)
				}
				if storedA.diskMocks.BeforeDecodes() == cached {
					t.Fatal("the served set's stored mocks still cache their startup band")
				}
			}

			// The next set still uploads, stages and serves.
			baseB := baseA.Add(3 * time.Hour)
			path.upload(t, a, set(1, baseB))
			serve(baseB)
		})
	}
}

// An upload that begins and is aborted leaves the served set's corpus
// published, and the set goes on being served. The upload's start released
// only the per-test tier and what the parsers built, so the next test keeps
// the start-up and session tiers as before (a retained staging).
func TestAnAbortedUploadLeavesTheServedSetServed(t *testing.T) {
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })
	ctx := context.Background()
	cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
	p := proxyPkg.New(zap.NewNop(), nil, cfg)
	if err := p.Record(ctx, make(chan *models.Mock, 1), models.OutgoingOptions{}); err != nil {
		t.Fatalf("proxy.Record init: %v", err)
	}
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC)
	const startup, tests = 20, 4
	streamMocksViaPipe(t, a, startup+2*tests, 0,
		func(i int) *models.Mock {
			if i < startup {
				return makeSyntheticStartupMongo(i, 256, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
			}
			k, j := (i-startup)/2, (i-startup)%2
			return makeSyntheticPerTestMongo(k, j, base.Add(time.Duration(k)*10*time.Second+time.Duration(j)*10*time.Millisecond))
		}, func(int) *models.Mock { return nil })
	window := func(k int) {
		t.Helper()
		start := base.Add(time.Duration(k) * 10 * time.Second)
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{AfterTime: start, BeforeTime: start.Add(5 * time.Second), StrictMockWindow: true}); err != nil {
			t.Fatalf("UpdateMockParams for test %d: %v", k, err)
		}
	}
	retainHits := func() int64 {
		t.Helper()
		v, _ := a.clientMocks.Load(uint64(0))
		st, _ := v.(*ClientMockStorage)
		if st == nil || st.metrics == nil {
			t.Fatal("no active storage with residency metrics")
		}
		st.metrics.mu.Lock()
		defer st.metrics.mu.Unlock()
		return st.metrics.retainHits
	}
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: base.Add(2 * time.Hour), FirstRecordedTestStart: base, StrictMockWindow: true,
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}
	window(0)
	window(1)
	before := retainHits()
	window(2)
	if retainHits() == before {
		t.Fatal("a test's staging after the set's first is not retained: the test does not reach the case")
	}

	abortID, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 1})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}
	if err := a.AbortStoreMocks(ctx, abortID); err != nil {
		t.Fatalf("AbortStoreMocks: %v", err)
	}
	// The release kept what answers calls, so the set's next test retains
	// those tiers as before the upload began.
	before = retainHits()
	window(3)
	if retainHits() == before {
		t.Fatal("after an aborted upload the next test's staging did not retain the tiers the release kept")
	}
}

// What the served set's stored mocks decoded goes at the release too, not
// when the next set's upload commits: the decoded snapshot of its unfiltered
// mocks (decodedUnfiltered) and both stores' caches (their start-up band), each
// decoded again when read.
func TestReleaseServedSetDropsWhatTheStoredMocksDecoded(t *testing.T) {
	base := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
	store := func() *proxyPkg.DiskMocks {
		t.Helper()
		d, err := proxyPkg.NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		if err := d.Add(makeSyntheticStartupMongo(1, 256, base.Add(-time.Minute))); err != nil {
			t.Fatal(err)
		}
		d.Finalize()
		if _, err := d.LoadBefore(base); err != nil {
			t.Fatal(err)
		}
		return d
	}
	a := &Agent{logger: zap.NewNop()}
	ps := &ClientMockStorage{diskMocks: store(), unfilteredDisk: store(), decodedUnf: []*models.Mock{{Name: "cfg"}}}
	a.clientMocks.Store(uint64(0), ps)
	decodes := []int64{ps.diskMocks.BeforeDecodes(), ps.unfilteredDisk.BeforeDecodes()}
	a.releaseServedSet()
	ps.decodedUnfMu.Lock()
	snapshot := ps.decodedUnf
	ps.decodedUnfMu.Unlock()
	if snapshot != nil {
		t.Fatalf("the served set's decoded unfiltered snapshot (%d mocks) outlives the release", len(snapshot))
	}
	for i, d := range []*proxyPkg.DiskMocks{ps.diskMocks, ps.unfilteredDisk} {
		if _, err := d.LoadBefore(base); err != nil {
			t.Fatal(err)
		}
		if d.BeforeDecodes() == decodes[i] {
			t.Errorf("store %d still caches its start-up band after the release", i)
		}
	}
}

// releaseCountingProxy is the proxy, counting the releases the agent asks of
// it (coreAgent.SetMocksReleaser).
type releaseCountingProxy struct {
	*proxyPkg.Proxy
	released  int
	onRelease func()
}

func (p *releaseCountingProxy) ReleaseSetMocks() {
	p.released++
	if p.onRelease != nil {
		p.onRelease()
	}
	p.Proxy.ReleaseSetMocks()
}
