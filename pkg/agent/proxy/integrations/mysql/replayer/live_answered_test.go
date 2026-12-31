package replayer

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type fakeLiveViewDb struct {
	fakeMockDb
	view          uint64
	kept          map[any]any
	onWhenRestage func()
}

func (f *fakeLiveViewDb) OwnedRecordings() (uint64, []*models.Mock, bool) {
	return f.view, nil, true
}

func (f *fakeLiveViewDb) Keep(slot any, mk func() any) (any, bool) {
	if f.kept == nil {
		f.kept = make(map[any]any)
	}
	v, ok := f.kept[slot]
	if !ok {
		v = mk()
		f.kept[slot] = v
	}
	return v, true
}

func (f *fakeLiveViewDb) WhenRestaged(_ any, _ func()) {
	if f.onWhenRestage != nil {
		cb := f.onWhenRestage
		f.onWhenRestage = nil
		cb()
	}
}

func TestMySQLLiveAnswered_InFlightWaitStaleViewAndClearIf(t *testing.T) {
	q := "SELECT total FROM orders WHERE id = '6ba7b810-9dad-41d1-80b4-00c04fd430c8'"
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: q},
		},
	}
	recMock := &models.Mock{
		Kind: models.MySQL,
		Name: "m-in-flight",
		Spec: models.MockSpec{
			Metadata: map[string]string{"database": "shop"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: "SELECT total FROM orders WHERE id = '550e8400-e29b-41d4-a716-446655440001'"},
				},
			}},
		},
	}
	resp1 := &mysql.Response{Payload: "ans-1"}
	resp2 := &mysql.Response{Payload: "ans-2"}
	resp3 := &mysql.Response{Payload: "ans-3"}
	dctx := &wire.DecodeContext{Database: "shop", Username: "alice"}

	// 1. In-flight wait closes the consume-to-file gap: lookup blocks until finish(true) publishes.
	db := &fakeLiveViewDb{view: 1}
	finish := beginMySQLLiveConsume(db, req, dctx, recMock, resp1)
	if finish == nil {
		t.Fatal("expected non-nil live consume guard")
	}
	done := make(chan mysqlLiveAnsweredEntry, 1)
	go func() {
		entry, ok := lookupMySQLLiveAnsweredEntry(context.Background(), db, req, dctx)
		if !ok {
			done <- mysqlLiveAnsweredEntry{}
			return
		}
		done <- entry
	}()
	select {
	case got := <-done:
		t.Fatalf("lookup returned before in-flight consume finished: %+v", got)
	case <-time.After(15 * time.Millisecond):
	}
	finish(true)
	select {
	case got := <-done:
		if got.resp != resp1 || !got.hasRec {
			t.Fatalf("post-finish lookup = %+v, want resp1 with hasRec=true", got)
		}
	case <-time.After(time.Second):
		t.Fatal("lookup hung after in-flight consume finished")
	}

	// 2. Stale older view (view=1) must NOT wipe newer open test (view=2).
	db2 := &fakeLiveViewDb{view: 2, kept: db.kept}
	finish2 := beginMySQLLiveConsume(db2, req, dctx, recMock, resp2)
	finish2(true)

	// Late caller carrying older view=1 files and looks up: must be ignored without wiping view=2.
	lateFinish := beginMySQLLiveConsume(db, req, dctx, recMock, resp1)
	lateFinish(true)
	if _, ok := lookupMySQLLiveAnsweredEntry(context.Background(), db, req, dctx); ok {
		t.Fatal("stale older view=1 lookup must return false once view=2 is active")
	}
	got2, ok2 := lookupMySQLLiveAnsweredEntry(context.Background(), db2, req, dctx)
	if !ok2 || got2.resp != resp2 {
		t.Fatalf("newer view=2 entry wiped by stale view=1: got=%+v ok=%v, want resp2", got2, ok2)
	}

	// 3. clearIf guard: if another test opens and files resp3 during WhenRestaged
	// before view=10 finishes its post-arm recheck, clearIf(view=10) must NOT wipe
	// the newer view=11 entry.
	db10 := &fakeLiveViewDb{view: 10}
	db11 := &fakeLiveViewDb{view: 11}
	db10.kept = make(map[any]any)
	db11.kept = db10.kept
	db10.onWhenRestage = func() {
		// Advance active view to 11 and file resp3 while db10 is arming WhenRestaged.
		db10.view = 11
		f11 := beginMySQLLiveConsume(db11, req, dctx, recMock, resp3)
		f11(true)
	}
	f10 := beginMySQLLiveConsume(db10, req, dctx, recMock, resp1)
	f10(true)
	got3, ok3 := lookupMySQLLiveAnsweredEntry(context.Background(), db11, req, dctx)
	if !ok3 || got3.resp != resp3 {
		t.Fatalf("clearIf wiped newer view=11 entry: got=%+v ok=%v, want resp3", got3, ok3)
	}

	// 4. M8: waiting side ends immediately when ctx is cancelled even while an
	// in-flight consume has not finished, and a deferred guard releases waiters
	// after a panic.
	dbWait := &fakeLiveViewDb{view: 20}
	finishHeld := beginMySQLLiveConsume(dbWait, req, dctx, recMock, resp1)
	defer finishHeld(false)
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	waitDone := make(chan struct{})
	go func() {
		waitMySQLLiveConsume(cancelCtx, dbWait, recMock.Name)
		_, _ = lookupMySQLLiveAnsweredEntry(cancelCtx, dbWait, req, dctx)
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(time.Second):
		t.Fatal("M8: waitMySQLLiveConsume / lookupMySQLLiveAnsweredEntry hung despite cancelled ctx")
	}

	dbPanic := &fakeLiveViewDb{view: 21}
	func() {
		defer func() { _ = recover() }()
		g := beginMySQLLiveConsume(dbPanic, req, dctx, recMock, resp1)
		defer func() {
			if g != nil {
				g(false)
			}
		}()
		panic("simulated store panic")
	}()
	panicWake := make(chan struct{})
	go func() {
		waitMySQLLiveConsume(context.Background(), dbPanic, recMock.Name)
		_, _ = lookupMySQLLiveAnsweredEntry(context.Background(), dbPanic, req, dctx)
		close(panicWake)
	}()
	select {
	case <-panicWake:
	case <-time.After(time.Second):
		t.Fatal("M8: waiters hung after deferred liveGuard released on panic")
	}
}
