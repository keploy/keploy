package generic

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type r33BlockingRecordedSetDB struct {
	integrations.MockMemDb
	mu               sync.RWMutex
	epoch            uint64
	recGen           uint64
	restagedCBs      []func()
	mocks            []*models.Mock
	blockBeforeRLock bool
	loadErrOnce      bool
	loadCalls        int
	panicOnLoad      bool

	enteredVisit chan struct{}
	releaseVisit chan struct{}
	enterOnce    sync.Once
}

func (d *r33BlockingRecordedSetDB) StagingEpoch() (uint64, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.epoch, true
}

func (d *r33BlockingRecordedSetDB) RecordedSetGen() (uint64, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.recGen, true
}

func (d *r33BlockingRecordedSetDB) RegisterRestaged(cb func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.restagedCBs = append(d.restagedCBs, cb)
}

func (d *r33BlockingRecordedSetDB) fireCloseActiveTestWindow() {
	// Mirrors MockManager.CloseActiveTestWindow holding swapMu while invoking
	// WhenRestaged callbacks -> dropIfStale.
	d.mu.Lock()
	d.epoch++
	cbs := append([]func(){}, d.restagedCBs...)
	for _, cb := range cbs {
		cb()
	}
	d.mu.Unlock()
}

func (d *r33BlockingRecordedSetDB) RangeAllRecordedSetRequestsOnly(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	// Mirrors MockManager.RangeAllRecordedSetRequestsOnly acquiring swapMu.RLock.
	if d.blockBeforeRLock && d.enteredVisit != nil {
		d.enterOnce.Do(func() {
			close(d.enteredVisit)
		})
		<-d.releaseVisit
	}
	d.mu.RLock()
	snap := append([]*models.Mock(nil), d.mocks...)
	d.mu.RUnlock()
	for _, m := range snap {
		mc := m
		cont := visit(mc.Name, func() (*models.Mock, error) {
			if !d.blockBeforeRLock && d.enteredVisit != nil {
				d.enterOnce.Do(func() {
					close(d.enteredVisit)
				})
				<-d.releaseVisit
			}
			if d.panicOnLoad {
				panic("simulated load panic")
			}
			d.mu.Lock()
			d.loadCalls++
			fail := d.loadErrOnce && d.loadCalls == 1
			d.mu.Unlock()
			if fail {
				return nil, errors.New("simulated transient disk load error")
			}
			return mc, nil
		})
		if !cont {
			return true, nil
		}
	}
	return true, nil
}

func (d *r33BlockingRecordedSetDB) RangeAllRecordedSet(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return d.RangeAllRecordedSetRequestsOnly(visit)
}

func (d *r33BlockingRecordedSetDB) RangeRecordedSet(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return d.RangeAllRecordedSetRequestsOnly(visit)
}

func r33MakeTDSSQLBatch(sql string) []byte {
	u16 := make([]byte, len(sql)*2)
	for i := 0; i < len(sql); i++ {
		u16[i*2] = sql[i]
	}
	pktLen := 8 + len(u16)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x01 // SQL_BATCH
	pkt[1] = 0x01 // EOM
	pkt[2] = byte(pktLen >> 8)
	pkt[3] = byte(pktLen)
	copy(pkt[8:], u16)
	return pkt
}

func r33MakeTDSMock(name string, raw []byte, recTS time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: recTS,
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: models.String,
					Data: string(raw),
				}},
			}},
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: models.String,
					Data: "ok-" + name,
				}},
			}},
		},
	}
}

// TestGenericAndTDS_NoDeadlockAcrossTestBoundary reproduces +
// - Read walk (tdsSetUUIDBelongsToOtherMock) overlapping test boundary
// (CloseActiveTestWindow -> WhenRestaged -> dropIfStale) MUST NOT deadlock.
// - Write walk (getOrBuildTDSRecordedWriteByUUID) overlapping test boundary
// (swapMu -> echo.mu -> tdsWriteUUIDMu) MUST NOT deadlock.
func TestGenericAndTDS_NoDeadlockAcrossTestBoundary(t *testing.T) {
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	uRead := "aa110001-0000-4000-8000-000000000001"
	uWrite := "bb110001-0000-4000-8000-000000000001"

	t.Run("read_walk_vs_boundary", func(t *testing.T) {
		m1 := r33MakeTDSMock("r-1", r33MakeTDSSQLBatch("SELECT v FROM t WHERE id = '"+uRead+"'"), recTS)
		db := &r33BlockingRecordedSetDB{
			epoch:            1,
			recGen:           1,
			mocks:            []*models.Mock{m1},
			blockBeforeRLock: true,
			enteredVisit:     make(chan struct{}),
			releaseVisit:     make(chan struct{}),
		}
		echo := &genericDynamicEchoState{epoch: 1, parsed: make(map[*models.Mock]*preparedGenericPayload)}
		db.RegisterRestaged(func() {
			echo.dropIfStale(db, true)
		})

		needles := &tdsUUIDNeedles{knownStrings: []string{uRead}}
		walkDone := make(chan bool, 1)
		go func() {
			walkDone <- tdsSetUUIDBelongsToOtherMock(db, echo, 1, "other-cand", needles)
		}()

		select {
		case <-db.enteredVisit:
		case <-time.After(2 * time.Second):
			t.Fatal("read walk never entered RangeAllRecordedSetRequestsOnly")
		}

		boundDone := make(chan struct{})
		go func() {
			db.fireCloseActiveTestWindow()
			close(boundDone)
		}()

		// Give boundary goroutine time to take swapMu + echo.mu before releasing walk.
		time.Sleep(50 * time.Millisecond)
		close(db.releaseVisit)

		select {
		case got := <-walkDone:
			if !got {
				t.Fatalf("read walk expected true (UUID belongs to r-1), got false")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: read walk blocked on swapMu/echo.mu while boundary held swapMu->echo.mu->tdsSetUUIDMu")
		}
		select {
		case <-boundDone:
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: boundary callback blocked waiting for tdsSetUUIDMu")
		}
	})

	t.Run("write_walk_vs_boundary", func(t *testing.T) {
		m1 := r33MakeTDSMock("w-1", r33MakeTDSSQLBatch("INSERT INTO t(id) VALUES ('"+uWrite+"')"), recTS)
		db := &r33BlockingRecordedSetDB{
			epoch:            1,
			recGen:           1,
			mocks:            []*models.Mock{m1},
			blockBeforeRLock: true,
			enteredVisit:     make(chan struct{}),
			releaseVisit:     make(chan struct{}),
		}
		echo := &genericDynamicEchoState{epoch: 1, parsed: make(map[*models.Mock]*preparedGenericPayload)}
		db.RegisterRestaged(func() {
			echo.dropIfStale(db, true)
		})

		walkDone := make(chan map[string][]string, 1)
		go func() {
			walkDone <- echo.getOrBuildTDSRecordedWriteByUUID(context.Background(), db)
		}()

		select {
		case <-db.enteredVisit:
		case <-time.After(2 * time.Second):
			t.Fatal("write walk never entered RangeAllRecordedSetRequestsOnly")
		}

		boundDone := make(chan struct{})
		go func() {
			db.fireCloseActiveTestWindow()
			close(boundDone)
		}()

		// Give boundary goroutine time to hold swapMu + echo.mu before releasing walk.
		time.Sleep(50 * time.Millisecond)
		close(db.releaseVisit)

		select {
		case got := <-walkDone:
			if len(got[uWrite]) != 1 || got[uWrite][0] != "w-1" {
				t.Fatalf("write walk expected w-1 for %s, got %v", uWrite, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: write walk blocked on swapMu while holding tdsWriteUUIDMu")
		}
		select {
		case <-boundDone:
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: boundary blocked on tdsWriteUUIDMu while write walk held it across visit")
		}
	})
}

// TestGenericAndTDS_WriteIdxLoadErrNotPoisoned verifies a transient load
// error during getOrBuildTDSRecordedWriteByUUID must not mark the incomplete
// index as scanned; a subsequent call retries and finds the mock.
func TestGenericAndTDS_WriteIdxLoadErrNotPoisoned(t *testing.T) {
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	uWrite := "ca110001-0000-4000-8000-000000000001"
	m1 := r33MakeTDSMock("w-f1", r33MakeTDSSQLBatch("INSERT INTO t(id) VALUES ('"+uWrite+"')"), recTS)
	db := &r33BlockingRecordedSetDB{
		epoch:       1,
		recGen:      1,
		mocks:       []*models.Mock{m1},
		loadErrOnce: true,
	}
	echo := &genericDynamicEchoState{epoch: 1, parsed: make(map[*models.Mock]*preparedGenericPayload)}
	_ = echo.getOrBuildTDSRecordedWriteByUUID(context.Background(), db)
	got2 := echo.getOrBuildTDSRecordedWriteByUUID(context.Background(), db)
	if len(got2[uWrite]) != 1 || got2[uWrite][0] != "w-f1" {
		t.Fatalf("F1: transient load error poisoned tdsWriteUUIDScanned; second call got %v, want [w-f1]", got2)
	}
}

// TestGenericAndTDS_LaterPauseBatchPanicClosesDone verifies if the leader
// panics during RangeAllRecordedSet, batch.done is still closed so followers
// never hang forever.
func TestGenericAndTDS_LaterPauseBatchPanicClosesDone(t *testing.T) {
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	m1 := r33MakeTDSMock("lp-1", r33MakeTDSSQLBatch("SELECT 1"), recTS)
	db := &r33BlockingRecordedSetDB{
		epoch:        1,
		recGen:       1,
		mocks:        []*models.Mock{m1},
		enteredVisit: make(chan struct{}),
		releaseVisit: make(chan struct{}),
		panicOnLoad:  true,
	}
	echo := &genericDynamicEchoState{epoch: 1, parsed: make(map[*models.Mock]*preparedGenericPayload)}

	leaderDone := make(chan any, 1)
	go func() {
		defer func() {
			leaderDone <- recover()
		}()
		_ = echo.lookupRecordedMocksByNameBatched(context.Background(), db, []string{"lp-1"})
	}()

	select {
	case <-db.enteredVisit:
	case <-time.After(2 * time.Second):
		t.Fatal("leader never entered visit")
	}

	// Manually attach a follower waiting on the leader's batch (after Gosched
	// detached s.laterPauseBatch, simulate an already-coalesced follower by
	// starting one before releaseVisit). Actually test both: a follower joining
	// right before panic via a separate blocking batch.
	close(db.releaseVisit)
	if p := <-leaderDone; p == nil {
		t.Fatal("expected simulated panic from leader")
	}

	// Now test 8 concurrent callers coalescing on a panicking leader: every
	// goroutine (leader or follower) must return without hanging on batch.done,
	// and a subsequent healthy call must succeed cleanly.
	db2 := &r33BlockingRecordedSetDB{
		epoch:       1,
		recGen:      1,
		mocks:       []*models.Mock{m1},
		panicOnLoad: true,
	}
	echo2 := &genericDynamicEchoState{epoch: 1, parsed: make(map[*models.Mock]*preparedGenericPayload)}
	const nCallers = 8
	var wg sync.WaitGroup
	allDone := make(chan struct{})
	for i := 0; i < nCallers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = recover() }()
			_ = echo2.lookupRecordedMocksByNameBatched(context.Background(), db2, []string{"lp-1"})
		}()
	}
	go func() {
		wg.Wait()
		close(allDone)
	}()
	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatal("HANG: follower hung forever because leader panicked without closing batch.done")
	}

	db2.panicOnLoad = false
	got := echo2.lookupRecordedMocksByNameBatched(context.Background(), db2, []string{"lp-1"})
	if got["lp-1"] == nil {
		t.Fatalf("F3: subsequent lookup after recovered panic failed, got %v", got)
	}
}
