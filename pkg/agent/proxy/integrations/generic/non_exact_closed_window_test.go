package generic

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// nonExactClosedWindowStubDB models a real MockManager in default non-exact
// mode (KEPLOY_PROVEN unset) after CloseActiveTestWindow clears
// IsTestWindowActive and scopeOpen:
//   - ExactServing() == false, ExactMatching() == true
//   - InBackground() == false (because scopeIsOpen() == false)
//   - UpdateUnFilteredMock does NOT remove recordings from GetSessionMocks
//     (matching MockManager.m.unfiltered where used recordings remain in the
//     tree and are tracked via IsRecordingUsed / SortOrder).
type nonExactClosedWindowStubDB struct {
	integrations.MockMemDb
	mu        sync.Mutex
	mocks     []*models.Mock
	used      map[string]bool
	stagedGen atomic.Uint64
	outRev    atomic.Uint64
	winActive atomic.Bool
	curWin    models.TestWindow
	runPlace  models.RunPlace
	kept      sync.Map
}

func (d *nonExactClosedWindowStubDB) CurrentTestWindow() (time.Time, time.Time) {
	return d.curWin.Start, d.curWin.End
}

func (d *nonExactClosedWindowStubDB) GetSessionMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, len(d.mocks))
	copy(out, d.mocks)
	return out, nil
}

func (d *nonExactClosedWindowStubDB) UpdateUnFilteredMock(old *models.Mock, _ *models.Mock) bool {
	if old == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.used == nil {
		d.used = make(map[string]bool)
	}
	d.used[old.Name] = true
	d.stagedGen.Add(1)
	return true
}

func (d *nonExactClosedWindowStubDB) DeleteFilteredMock(m models.Mock) bool {
	return d.UpdateUnFilteredMock(&m, &m)
}

func (d *nonExactClosedWindowStubDB) MarkMockAsUsed(m models.Mock) bool {
	return d.UpdateUnFilteredMock(&m, &m)
}

func (d *nonExactClosedWindowStubDB) ExactServing() bool       { return false }
func (d *nonExactClosedWindowStubDB) ExactMatchingArmed() bool { return true }
func (d *nonExactClosedWindowStubDB) IsTestWindowActive() bool { return d.winActive.Load() }
func (d *nonExactClosedWindowStubDB) HasFirstTestFired() bool  { return true }
func (d *nonExactClosedWindowStubDB) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{Active: d.winActive.Load(), FirstTestFired: true}
}
func (d *nonExactClosedWindowStubDB) StagingEpoch() uint64 { return 1 }
func (d *nonExactClosedWindowStubDB) StagingGeneration() uint64 {
	return d.stagedGen.Load()
}
func (d *nonExactClosedWindowStubDB) StagingGenerationByKind(models.Kind) uint64 {
	return d.stagedGen.Load()
}
func (d *nonExactClosedWindowStubDB) MockSpent(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.used[name]
}
func (d *nonExactClosedWindowStubDB) OutsidePoolRevision(models.Kind) uint64 {
	return d.outRev.Load()
}
func (d *nonExactClosedWindowStubDB) RunPlace() models.RunPlace          { return d.runPlace }
func (d *nonExactClosedWindowStubDB) RunPlaceChanged() <-chan struct{}   { return nil }
func (d *nonExactClosedWindowStubDB) OpenTestRecordings() []*models.Mock { return nil }
func (d *nonExactClosedWindowStubDB) ClaimHold(string) bool              { return false }
func (d *nonExactClosedWindowStubDB) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return nil, false
}
func (d *nonExactClosedWindowStubDB) Keep(key any, init func() any) (any, bool) {
	if v, ok := d.kept.Load(key); ok {
		return v, true
	}
	v := init()
	actual, _ := d.kept.LoadOrStore(key, v)
	return actual, true
}

var (
	_ integrations.ExactServingReader               = (*nonExactClosedWindowStubDB)(nil)
	_ integrations.ExactMatchingReader              = (*nonExactClosedWindowStubDB)(nil)
	_ integrations.StagingGenerations               = (*nonExactClosedWindowStubDB)(nil)
	_ integrations.ParserKeep                       = (*nonExactClosedWindowStubDB)(nil)
	_ integrations.RunPlacer                        = (*nonExactClosedWindowStubDB)(nil)
	_ integrations.RecordingUsedChecker             = (*nonExactClosedWindowStubDB)(nil)
	_ integrations.OutsideEveryTestRecordingChecker = (*nonExactClosedWindowStubDB)(nil)
)

func (d *nonExactClosedWindowStubDB) WhenRestaged(func()) func() { return func() {} }
func (d *nonExactClosedWindowStubDB) IsRecordingUsed(m *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return m != nil && d.used[m.Name]
}
func (d *nonExactClosedWindowStubDB) IsOutsideEveryTestRecording(*models.Mock) bool { return true }

// baseWrappedClosedWindowDB mirrors proxy.heldScope (decode.go HoldToRound):
// it exposes BaseMockDb() pointing to the root MockManager without directly
// implementing ParserKeep or RootMockMemDb.
type baseWrappedClosedWindowDB struct {
	integrations.MockMemDb
	base *nonExactClosedWindowStubDB
}

func (w *baseWrappedClosedWindowDB) BaseMockDb() integrations.MockMemDb { return w.base }
func (w *baseWrappedClosedWindowDB) ExactServing() bool                 { return false }
func (w *baseWrappedClosedWindowDB) ExactMatchingArmed() bool           { return true }
func (w *baseWrappedClosedWindowDB) IsTestWindowActive() bool           { return w.base.IsTestWindowActive() }
func (w *baseWrappedClosedWindowDB) StagingEpoch() uint64               { return w.base.StagingEpoch() }
func (w *baseWrappedClosedWindowDB) StagingGeneration() uint64          { return w.base.StagingGeneration() }
func (w *baseWrappedClosedWindowDB) StagingGenerationByKind(k models.Kind) uint64 {
	return w.base.StagingGenerationByKind(k)
}
func (w *baseWrappedClosedWindowDB) MockSpent(name string) bool { return w.base.MockSpent(name) }
func (w *baseWrappedClosedWindowDB) OutsidePoolRevision(k models.Kind) uint64 {
	return w.base.OutsidePoolRevision(k)
}
func (w *baseWrappedClosedWindowDB) IsRecordingUsed(m *models.Mock) bool {
	return w.base.IsRecordingUsed(m)
}
func (w *baseWrappedClosedWindowDB) IsOutsideEveryTestRecording(m *models.Mock) bool {
	return w.base.IsOutsideEveryTestRecording(m)
}
func (w *baseWrappedClosedWindowDB) RunPlace() models.RunPlace { return w.base.RunPlace() }
func (w *baseWrappedClosedWindowDB) RunPlaceChanged() <-chan struct{} {
	return w.base.RunPlaceChanged()
}
func (w *baseWrappedClosedWindowDB) OpenTestRecordings() []*models.Mock {
	return w.base.OpenTestRecordings()
}
func (w *baseWrappedClosedWindowDB) ClaimHold(name string) bool { return w.base.ClaimHold(name) }
func (w *baseWrappedClosedWindowDB) IdleUntilRunPlaceChanges(ch <-chan struct{}, mark func() func()) (func(), bool) {
	return w.base.IdleUntilRunPlaceChanges(ch, mark)
}
func (w *baseWrappedClosedWindowDB) Keep(key any, init func() any) (any, bool) {
	return w.base.Keep(key, init)
}
func (w *baseWrappedClosedWindowDB) WhenRestaged(fn func()) func() { return w.base.WhenRestaged(fn) }

var (
	_ integrations.ExactServingReader               = (*baseWrappedClosedWindowDB)(nil)
	_ integrations.ExactMatchingReader              = (*baseWrappedClosedWindowDB)(nil)
	_ integrations.StagingGenerations               = (*baseWrappedClosedWindowDB)(nil)
	_ integrations.RunPlacer                        = (*baseWrappedClosedWindowDB)(nil)
	_ integrations.RecordingUsedChecker             = (*baseWrappedClosedWindowDB)(nil)
	_ integrations.OutsideEveryTestRecordingChecker = (*baseWrappedClosedWindowDB)(nil)
)

func makeTestTDSOutputInsert(table, worker, ts string) []byte {
	encodeU16 := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	appendNVar := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeU16(name)...)
		dst = append(dst, 0x00, 0xe7)
		u := encodeU16(val)
		var ml [2]byte
		binary.LittleEndian.PutUint16(ml[:], 4000)
		dst = append(dst, ml[:]...)
		dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34)
		var vl [2]byte
		binary.LittleEndian.PutUint16(vl[:], uint16(len(u)))
		dst = append(dst, vl[:]...)
		return append(dst, u...)
	}
	body := make([]byte, 22)
	binary.LittleEndian.PutUint32(body[0:4], 22)
	binary.LittleEndian.PutUint32(body[4:8], 18)
	binary.LittleEndian.PutUint16(body[8:10], 2)
	body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
	body = appendNVar(body, "", fmt.Sprintf("INSERT INTO %s(payload) OUTPUT INSERTED.n VALUES (@p1)", table))
	body = appendNVar(body, "", "@p1 nvarchar(4000)")
	body = appendNVar(body, "@p1", fmt.Sprintf(`{"worker":%q,"ts":%q}`, worker, ts))
	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x03
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 0x01
	copy(pkt[8:], body)
	return pkt
}

func makeTestTDSWriteMock(name, table, worker string, at time.Time, resp string) *models.Mock {
	req := makeTestTDSOutputInsert(table, worker, at.Format(time.RFC3339Nano))
	return &models.Mock{
		Kind: models.GENERIC,
		Name: name,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: resp}},
			}},
		},
	}
}

// TestNonExactClosedWindow_Pause2SkipsEarlierUsedAndRefusesExtras reproduces
// the exact "one pause behind" order in default non-exact mode after
// CloseActiveTestWindow:
//   - Pause 1's recording is already USED but remains in m.unfiltered ahead of
//     Pause 2's unused recording.
//   - In Pause 2 (IsTestWindowActive == false, Reached == 3 -> pause 2), the
//     first write MUST receive Pause 2's unused recording (never Pause 1's used
//     recording), and an extra write MUST be refused (never repeating Pause 2's
//     recording via snap.ownAll or Last Door).
func TestNonExactClosedWindow_Pause2SkipsEarlierUsedAndRefusesExtras(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-2 * time.Minute)
	w1 := models.TestWindow{Start: t0, End: t0.Add(time.Second)}
	w2 := models.TestWindow{Start: t0.Add(4 * time.Second), End: t0.Add(5 * time.Second)}
	sched := models.NewWindowSchedule([]models.TestWindow{w1, w2})

	p1Used := makeTestTDSWriteMock("p1-beat-used", "v_more_beat", "mailer", t0.Add(2*time.Second), "row-1")
	p2Unused := makeTestTDSWriteMock("p2-beat-unused", "v_more_beat", "mailer", t0.Add(6*time.Second), "row-9")
	p1OneUsed := makeTestTDSWriteMock("p1-one-used", "v_more_one", "mailer-bravo", t0.Add(2*time.Second+50*time.Millisecond), "row-1")
	p2One := makeTestTDSWriteMock("p2-one-unused", "v_more_one", "mailer-bravo", t0.Add(6*time.Second+50*time.Millisecond), "row-2")

	for _, tc := range []struct {
		name      string
		wrap      bool
		winActive bool
	}{
		{name: "direct_root_closed", wrap: false, winActive: false},
		{name: "base_wrapped_held_scope_closed", wrap: true, winActive: false},
		{name: "base_wrapped_held_scope_open_test", wrap: true, winActive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := &nonExactClosedWindowStubDB{
				mocks:    []*models.Mock{p1Used, p2Unused, p1OneUsed, p2One},
				used:     map[string]bool{"p1-beat-used": true, "p1-one-used": true},
				curWin:   w2,
				runPlace: models.RunPlace{Windows: sched, Reached: 3},
			}
			if tc.winActive {
				// Pause 2 while test 3 (after w2) is already open:
				// CurrentPauseIndex resolves pause 2 via Reached=4.
				root.runPlace.Reached = 4
			}
			root.stagedGen.Store(1)
			root.outRev.Store(1)
			root.winActive.Store(tc.winActive)

			var db integrations.MockMemDb = root
			if tc.wrap {
				db = &baseWrappedClosedWindowDB{MockMemDb: root, base: root}
				if _, hasRoot := any(db).(genericRootUnwrapper); hasRoot {
					t.Fatal("baseWrappedClosedWindowDB must unwrap via BaseMockDb, not RootMockMemDb")
				}
			}

			liveBeat1 := makeTestTDSOutputInsert("v_more_beat", "mailer", now.Format(time.RFC3339Nano))
			ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{liveBeat1}, db)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "row-9" {
				t.Fatalf("pause-2 beat call 1: ok=%v err=%v resp=%+v, want row-9 (never earlier used row-1)", ok, err, resp)
			}

			liveBeatExtra := makeTestTDSOutputInsert("v_more_beat", "mailer", now.Add(time.Second).Format(time.RFC3339Nano))
			ok, resp, err = fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{liveBeatExtra}, db)
			if err != nil || ok {
				t.Fatalf("pause-2 beat extra call must be refused (never repeat used or steal earlier pause), got ok=%v err=%v resp=%+v", ok, err, resp)
			}

			liveOne1 := makeTestTDSOutputInsert("v_more_one", "mailer-bravo", now.Add(2*time.Second).Format(time.RFC3339Nano))
			ok, resp, err = fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{liveOne1}, db)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "row-2" {
				t.Fatalf("pause-2 one call 1: ok=%v err=%v resp=%+v, want row-2", ok, err, resp)
			}

			liveOneExtra := makeTestTDSOutputInsert("v_more_one", "mailer-bravo", now.Add(3*time.Second).Format(time.RFC3339Nano))
			ok, resp, err = fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{liveOneExtra}, db)
			if err != nil || ok {
				t.Fatalf("pause-2 one extra call must be refused (never repeat own recording after UpdateUnFilteredMock), got ok=%v err=%v resp=%+v", ok, err, resp)
			}
		})
	}
}
