package proxy

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type wrappedByNameDB struct {
	integrations.MockMemDb
}

func (w *wrappedByNameDB) BaseMockDb() integrations.MockMemDb {
	return w.MockMemDb
}

type cyclicByNameDB struct {
	integrations.MockMemDb
	next integrations.MockMemDb
}

func (c *cyclicByNameDB) BaseMockDb() integrations.MockMemDb {
	return c.next
}

type reportingGenericParser struct {
	integrations.Integrations
	reportInBand bool
	returnErr    func(missErr error) error
	reportedOK   atomic.Bool
}

func (p *reportingGenericParser) MockOutgoing(ctx context.Context, _ net.Conn, _ *models.ConditionalDstCfg, _ integrations.MockMemDb, _ models.OutgoingOptions) error {
	missErr := models.NewMockMismatchError(models.ErrNoMockMatched, &models.MockMismatchReport{
		Protocol: "generic",
	})
	if p.reportInBand {
		p.reportedOK.Store(models.ReportMockMismatch(ctx, missErr))
	}
	if p.returnErr != nil {
		return p.returnErr(missErr)
	}
	return nil
}

func TestMockManager_LoadRecordedSetMockByName_ResidentDiskAndReset(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	now := time.Now()
	resUnf := &models.Mock{
		Version: models.GetVersion(),
		Name:    "res-generic-unf",
		Kind:    models.GENERIC,
		Spec:    models.MockSpec{ReqTimestampMock: now},
	}
	resFilt := &models.Mock{
		Version: models.GetVersion(),
		Name:    "res-generic-filt",
		Kind:    models.GENERIC,
		Spec:    models.MockSpec{ReqTimestampMock: now.Add(time.Millisecond)},
	}
	httpMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "res-http-1",
		Kind:    models.HTTP,
		Spec:    models.MockSpec{ReqTimestampMock: now.Add(2 * time.Millisecond)},
	}
	diskMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "disk-generic-2",
		Kind:    models.GENERIC,
		Spec:    models.MockSpec{ReqTimestampMock: now.Add(3 * time.Millisecond)},
	}

	var diskCalls atomic.Int32
	diskErr := errors.New("disk-read-failed")
	mm.SetRecordedByName(func(name string) (*models.Mock, error) {
		diskCalls.Add(1)
		switch name {
		case diskMock.Name:
			return diskMock, nil
		case "disk-err":
			return nil, diskErr
		default:
			return nil, nil
		}
	})
	mm.SetFilteredMocks([]*models.Mock{resFilt})
	mm.SetUnFilteredMocks([]*models.Mock{resUnf, httpMock})

	// 1. Resident unfiltered + filtered mocks resolve without touching disk callback.
	for _, want := range []*models.Mock{resUnf, resFilt} {
		got, supported, err := integrations.LoadRecordedSetMockByName(&wrappedByNameDB{MockMemDb: mm}, models.GENERIC, want.Name)
		if err != nil || !supported || got != want {
			t.Fatalf("resident lookup %s: got=(%v, %v, %v) want=(%v, true, nil)", want.Name, got, supported, err, want)
		}
	}
	if diskCalls.Load() != 0 {
		t.Fatalf("resident hits unexpectedly called disk loader %d times", diskCalls.Load())
	}

	// 2. Kind mismatch on resident mock does not leak across kinds.
	got, supported, err := integrations.LoadRecordedSetMockByName(mm, models.GENERIC, httpMock.Name)
	if err != nil || !supported || got != nil {
		t.Fatalf("resident kind mismatch: got=(%v, %v, %v) want=(nil, true, nil)", got, supported, err)
	}

	// 3. Evicted on-disk mock resolves via SetRecordedByName through wrappers
	// (custom BaseMockDb, scopedMockDb, and heldScope).
	scoped := &scopedMockDb{MockMemDb: mm}
	held := &heldScope{MockManager: mm}
	for _, db := range []integrations.MockMemDb{mm, &wrappedByNameDB{MockMemDb: mm}, scoped, held} {
		got, supported, err = integrations.LoadRecordedSetMockByName(db, models.GENERIC, diskMock.Name)
		if err != nil || !supported || got != diskMock {
			t.Fatalf("disk lookup via %T: got=(%v, %v, %v) want=(%v, true, nil)", db, got, supported, err, diskMock)
		}
	}

	// 4. Cyclic BaseMockDb wrapper terminates cleanly without hanging.
	c1 := &cyclicByNameDB{}
	c2 := &cyclicByNameDB{next: c1}
	c1.next = c2
	got, supported, err = integrations.LoadRecordedSetMockByName(c1, models.GENERIC, diskMock.Name)
	if err != nil || supported || got != nil {
		t.Fatalf("cyclic wrapper lookup: got=(%v, %v, %v) want=(nil, false, nil)", got, supported, err)
	}

	// 5. Wrong kind on disk mock returns nil without error.
	got, supported, err = integrations.LoadRecordedSetMockByName(mm, models.HTTP, diskMock.Name)
	if err != nil || !supported || got != nil {
		t.Fatalf("disk wrong-kind lookup: got=(%v, %v, %v) want=(nil, true, nil)", got, supported, err)
	}

	// 6. Disk error propagates fail-closed.
	_, supported, err = integrations.LoadRecordedSetMockByName(mm, models.GENERIC, "disk-err")
	if !supported || !errors.Is(err, diskErr) {
		t.Fatalf("disk error lookup: supported=%v err=%v want=(true, %v)", supported, err, diskErr)
	}

	// 7. Worker manager syncRecordedSources installs pending byNameSrc.
	wm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(wm.Close)
	wm.SetRecordedByName(func(name string) (*models.Mock, error) {
		if name == diskMock.Name {
			return diskMock, nil
		}
		return nil, nil
	})
	wm.syncRecordedSources()
	got, supported, err = integrations.LoadRecordedSetMockByName(wm, models.GENERIC, diskMock.Name)
	if err != nil || !supported || got != diskMock {
		t.Fatalf("syncRecordedSources lookup: got=(%v, %v, %v) want=(%v, true, nil)", got, supported, err, diskMock)
	}

	// 8. ResetForReplaySession clears BOTH byNameSrc and byNameStaged so a
	// previous session's DiskMocks cannot leak into or after reset.
	callsBeforeReset := diskCalls.Load()
	mm.ResetForReplaySession()
	got, supported, err = integrations.LoadRecordedSetMockByName(mm, models.GENERIC, diskMock.Name)
	if err != nil || !supported || got != nil {
		t.Fatalf("post-reset lookup: got=(%v, %v, %v) want=(nil, true, nil)", got, supported, err)
	}
	// A subsequent staging without a new SetRecordedByName must NOT resurrect Set A's loader.
	mm.SetUnFilteredMocks(nil)
	got, supported, err = integrations.LoadRecordedSetMockByName(mm, models.GENERIC, diskMock.Name)
	if err != nil || !supported || got != nil {
		t.Fatalf("post-reset restage lookup: got=(%v, %v, %v) want=(nil, true, nil)", got, supported, err)
	}
	if diskCalls.Load() != callsBeforeReset {
		t.Fatalf("ResetForReplaySession leaked Set A byName loader: calls before=%d after=%d", callsBeforeReset, diskCalls.Load())
	}
}

func TestMockManager_LoadRecordedSetMockByName_UnindexedTreeFallback(t *testing.T) {
	unindexed := NewTreeDb(customComparator)
	// NewTreeDb starts without trackByName enabled unless enableNameIndex is called.
	mk := &models.Mock{
		Version: models.GetVersion(),
		Name:    "unindexed-generic-1",
		Kind:    models.GENERIC,
		TestModeInfo: models.TestModeInfo{
			ID: 1,
		},
	}
	unindexed.insert(mk.TestModeInfo, mk)

	mm := NewMockManager(nil, unindexed, zap.NewNop())
	t.Cleanup(mm.Close)

	got, supported, err := integrations.LoadRecordedSetMockByName(mm, models.GENERIC, mk.Name)
	if err != nil || !supported || got != mk {
		t.Fatalf("unindexed tree fallback: got=(%v, %v, %v) want=(%v, true, nil)", got, supported, err, mk)
	}
}

func TestMockManager_LoadRecordedSetMockByName_ConcurrentRace(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	diskMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "race-disk-1",
		Kind:    models.GENERIC,
		Spec:    models.MockSpec{ReqTimestampMock: time.Now()},
	}
	resMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "race-res-1",
		Kind:    models.GENERIC,
		Spec:    models.MockSpec{ReqTimestampMock: time.Now()},
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _, _ = integrations.LoadRecordedSetMockByName(mm, models.GENERIC, diskMock.Name)
					_, _, _ = integrations.LoadRecordedSetMockByName(mm, models.GENERIC, resMock.Name)
				}
			}
		}()
	}
	for i := 0; i < 20; i++ {
		mm.SetRecordedByName(func(name string) (*models.Mock, error) {
			if name == diskMock.Name {
				return diskMock, nil
			}
			return nil, nil
		})
		mm.SetUnFilteredMocks([]*models.Mock{resMock})
		mm.ResetForReplaySession()
	}
	close(stop)
	wg.Wait()
}

func TestMockGenericOutgoing_MismatchReporterSingleReport(t *testing.T) {
	t.Run("in-band report keeps conn alive and reports once", func(t *testing.T) {
		parser := &reportingGenericParser{reportInBand: true}
		p := &Proxy{
			logger:       zap.NewNop(),
			errChannel:   make(chan error, 4),
			Integrations: map[integrations.IntegrationType]integrations.Integrations{integrations.GENERIC: parser},
		}
		srcRaw, destRaw, cleanup := tcpConnPair(t)
		defer cleanup()
		_ = destRaw.Close()

		opts := models.OutgoingOptions{SrcPid: 123, SrcInstance: 9}
		err := p.mockGenericOutgoing(context.Background(), srcRaw, &models.ConditionalDstCfg{Addr: "127.0.0.1:1433"}, nil, opts, zap.NewNop())
		if err != nil {
			t.Fatalf("mockGenericOutgoing returned %v, want nil when in-band refusal kept connection alive", err)
		}
		if !parser.reportedOK.Load() {
			t.Fatal("models.ReportMockMismatch returned false inside mockGenericOutgoing; reporter was not wired")
		}
		if got := len(p.errChannel); got != 1 {
			t.Fatalf("errChannel len = %d, want 1", got)
		}
		ev := <-p.errChannel
		pe, ok := ev.(models.ParserError)
		if !ok || pe.Instance != 9 {
			t.Fatalf("reported event = %#v, want ParserError with Instance=9", ev)
		}
	})

	t.Run("in-band report plus MismatchReported return never double-reports", func(t *testing.T) {
		parser := &reportingGenericParser{
			reportInBand: true,
			returnErr: func(missErr error) error {
				return models.MismatchReported{Err: missErr}
			},
		}
		p := &Proxy{
			logger:       zap.NewNop(),
			errChannel:   make(chan error, 4),
			Integrations: map[integrations.IntegrationType]integrations.Integrations{integrations.GENERIC: parser},
		}
		srcRaw, destRaw, cleanup := tcpConnPair(t)
		defer cleanup()
		_ = destRaw.Close()

		opts := models.OutgoingOptions{SrcPid: 123, SrcInstance: 11}
		err := p.mockGenericOutgoing(context.Background(), srcRaw, &models.ConditionalDstCfg{Addr: "127.0.0.1:1433"}, nil, opts, zap.NewNop())
		var rm reportedMiss
		if !errors.As(err, &rm) {
			t.Fatalf("mockGenericOutgoing returned %#v, want reportedMiss", err)
		}
		if !parser.reportedOK.Load() {
			t.Fatal("models.ReportMockMismatch returned false inside mockGenericOutgoing")
		}
		if got := len(p.errChannel); got != 1 {
			t.Fatalf("errChannel len = %d, want exactly 1 (no double report on MismatchReported)", got)
		}
	})

	t.Run("unreported miss still reports once via mockFailedFrom", func(t *testing.T) {
		parser := &reportingGenericParser{
			reportInBand: false,
			returnErr: func(missErr error) error {
				return missErr
			},
		}
		p := &Proxy{
			logger:       zap.NewNop(),
			errChannel:   make(chan error, 4),
			Integrations: map[integrations.IntegrationType]integrations.Integrations{integrations.GENERIC: parser},
		}
		srcRaw, destRaw, cleanup := tcpConnPair(t)
		defer cleanup()
		_ = destRaw.Close()

		opts := models.OutgoingOptions{SrcPid: 123, SrcInstance: 12}
		err := p.mockGenericOutgoing(context.Background(), srcRaw, &models.ConditionalDstCfg{Addr: "127.0.0.1:1433"}, nil, opts, zap.NewNop())
		var rm reportedMiss
		if !errors.As(err, &rm) {
			t.Fatalf("mockGenericOutgoing returned %#v, want reportedMiss", err)
		}
		if got := len(p.errChannel); got != 1 {
			t.Fatalf("errChannel len = %d, want 1", got)
		}
	})
}
