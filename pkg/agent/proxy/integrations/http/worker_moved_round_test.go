package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type workerMovedMockDb struct {
	integrations.MockMemDb
	perTest []*models.Mock
	worker  map[string]bool
	spent   map[string]bool
	staged  uint64
	tracker *learn.Tracker
}

func (d *workerMovedMockDb) GetFilteredMocks() ([]*models.Mock, error)        { return d.perTest, nil }
func (d *workerMovedMockDb) GetUnFilteredMocks() ([]*models.Mock, error)      { return nil, nil }
func (d *workerMovedMockDb) GetPerTestMocksInWindow() ([]*models.Mock, error) { return d.perTest, nil }
func (d *workerMovedMockDb) GetSessionMocks() ([]*models.Mock, error)         { return nil, nil }
func (d *workerMovedMockDb) GetStartupMocks() ([]*models.Mock, error)         { return nil, nil }
func (d *workerMovedMockDb) GetConnectionMocks(string) ([]*models.Mock, error) {
	return nil, nil
}
func (d *workerMovedMockDb) UpdateUnFilteredMock(_, _ *models.Mock) bool { return true }
func (d *workerMovedMockDb) DeleteFilteredMock(m models.Mock) bool {
	if d.spent == nil {
		d.spent = map[string]bool{}
	}
	if d.spent[m.Name] {
		return false
	}
	d.spent[m.Name] = true
	if d.tracker != nil {
		d.tracker.ServedMock(&m)
	}
	return true
}
func (d *workerMovedMockDb) DeleteUnFilteredMock(m models.Mock) bool {
	return d.DeleteFilteredMock(m)
}
func (d *workerMovedMockDb) DeleteStartupMock(models.Mock) bool { return false }
func (d *workerMovedMockDb) MarkMockAsUsed(m models.Mock) bool {
	if d.tracker != nil {
		d.tracker.ServedMock(&m)
	}
	return true
}
func (d *workerMovedMockDb) Spent(m *models.Mock) bool {
	return m != nil && d.spent != nil && d.spent[m.Name]
}
func (d *workerMovedMockDb) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	return d, func() bool { return d.staged != call.Epoch() }
}
func (d *workerMovedMockDb) SetFilteredMocks([]*models.Mock)           {}
func (d *workerMovedMockDb) SetUnFilteredMocks([]*models.Mock)         {}
func (d *workerMovedMockDb) SetStartupMocks([]*models.Mock)            {}
func (d *workerMovedMockDb) GetMySQLCounts() (total, config, data int) { return 0, 0, 0 }
func (d *workerMovedMockDb) ClaimOnce(string) bool                     { return false }
func (d *workerMovedMockDb) ExactServing() bool                        { return true }
func (d *workerMovedMockDb) MarkCallRound() integrations.CallRound {
	return integrations.NewCallRound(d.staged, nil)
}
func (d *workerMovedMockDb) FindStagedNotOwned(_ models.Kind, _ integrations.CallRound, _ func(*models.Mock) bool) (string, bool) {
	return "", false
}
func (d *workerMovedMockDb) SequenceView() (integrations.SequenceView, bool) {
	return integrations.SequenceView{
		Worker: func(m *models.Mock) bool { return m != nil && d.worker[m.Name] },
	}, true
}

func TestServeExactWorkerOnMovedRound(t *testing.T) {
	h := &HTTP{Logger: zap.NewNop()}
	base := time.Date(2026, 12, 22, 23, 58, 35, 0, time.UTC)

	mk := func(name, path string, extraHdr map[string]string, consume models.ConsumeMode) *models.Mock {
		hdr := map[string]string{"Host": "127.0.0.1:9099"}
		for k, v := range extraHdr {
			hdr[k] = v
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"lifetime": "perTest"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        path,
					Header:     hdr,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"mock":"` + name + `"}`,
				},
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
				Consume:  consume,
			},
		}
	}

	reqOf := func(path string, extraHdr map[string]string) *req {
		hdr := nethttp.Header{"Host": {"127.0.0.1:9099"}}
		for k, v := range extraHdr {
			hdr.Set(k, v)
		}
		u, _ := url.Parse(path)
		return &req{method: "GET", url: u, header: hdr}
	}

	t.Run("positive: exact worker poll served in same staging epoch and states served view", func(t *testing.T) {
		tr := learn.NewTracker()
		tr.NewSet()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)

		statusMk := mk("mock-worker-status", "/status", nil, models.ConsumeCursorSaturate)
		db := &workerMovedMockDb{
			perTest: []*models.Mock{statusMk},
			worker:  map[string]bool{"mock-worker-status": true},
			staged:  7,
			tracker: tr,
		}
		got, err := h.serveExactWorkerOnMovedRound(ctx, reqOf("/status", nil), db, integrations.NewCallRound(7, nil), nil, nil, nil, true)
		if err != nil || got == nil || got.Name != "mock-worker-status" {
			t.Fatalf("expected mock-worker-status, got mock=%v err=%v", got, err)
		}
		// Verify ServedMockLive was stated so subsequent learn decisions do NOT hit viewUnstated.
		p := tr.Placed()
		raw := make([]learn.Raw, 0, len(p.Served))
		for _, m := range p.Served {
			raw = append(raw, p.Order.ServedView(m, learn.RawOf(m, true).ServedAs(1)))
		}
		ds := learn.Decide(learn.Input{
			Drifts:  tr.Drifts(),
			Drift:   []string{"body.id"},
			Rec:     learn.Shape{Leaves: map[string]learn.Leaf{"body.id": {Path: "body.id", Noise: "body.id", Type: learn.String, Value: "recid111"}}},
			Live:    learn.Shape{Leaves: map[string]learn.Leaf{"body.id": {Path: "body.id", Noise: "body.id", Type: learn.String, Value: "liveid222"}}},
			At:      base.Add(10 * time.Millisecond),
			Arrived: base.Add(10 * time.Millisecond),
			Raw:     raw,
			Test:    "test-1",
			Mock:    "mock-later",
			Caps:    learn.Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true},
		})
		if len(ds) != 1 || (ds[0].Refusal != nil && strings.Contains(ds[0].Line, "mock-worker-status")) {
			t.Fatalf("served worker mock left viewUnstated in learn.Tracker: %+v", ds)
		}
	})

	t.Run("counter: cannot serve another consumer or another topic", func(t *testing.T) {
		pollA := mk("mock-poll-a", "/poll?topic=orders&consumer=c1", map[string]string{"X-Consumer": "c1"}, models.ConsumeReuse)
		db := &workerMovedMockDb{
			perTest: []*models.Mock{pollA},
			worker:  map[string]bool{"mock-poll-a": true},
			staged:  7,
		}
		// Different consumer header
		if got, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/poll?topic=orders&consumer=c1", map[string]string{"X-Consumer": "c2"}), db, integrations.NewCallRound(7, nil), nil, nil, nil, true); err != nil || got != nil {
			t.Fatalf("other consumer header matched: got=%v err=%v", got, err)
		}
		// Different consumer query param
		if got, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/poll?topic=orders&consumer=c2", map[string]string{"X-Consumer": "c1"}), db, integrations.NewCallRound(7, nil), nil, nil, nil, true); err != nil || got != nil {
			t.Fatalf("other consumer query matched: got=%v err=%v", got, err)
		}
		// Different topic query param
		if got, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/poll?topic=payments&consumer=c1", map[string]string{"X-Consumer": "c1"}), db, integrations.NewCallRound(7, nil), nil, nil, nil, true); err != nil || got != nil {
			t.Fatalf("other topic matched: got=%v err=%v", got, err)
		}
	})

	t.Run("counter: cannot serve a one-shot per-test worker round twice", func(t *testing.T) {
		round1 := mk("mock-round-1", "/poll?topic=orders&consumer=c1", nil, models.ConsumeReuse)
		db := &workerMovedMockDb{
			perTest: []*models.Mock{round1},
			worker:  map[string]bool{"mock-round-1": true},
			staged:  7,
		}
		got1, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/poll?topic=orders&consumer=c1", nil), db, integrations.NewCallRound(7, nil), nil, nil, nil, true)
		if err != nil || got1 == nil || got1.Name != "mock-round-1" {
			t.Fatalf("first serve of one-shot round failed: got=%v err=%v", got1, err)
		}
		// Second identical call MUST NOT serve round-1 again!
		got2, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/poll?topic=orders&consumer=c1", nil), db, integrations.NewCallRound(7, nil), nil, nil, nil, true)
		if err != nil || got2 != nil {
			t.Fatalf("one-shot round served twice! got2=%v err=%v", got2, err)
		}
	})

	t.Run("counter: cannot serve test-owned or earlier-test recording or steal when current test owns same URL", func(t *testing.T) {
		testOwned := mk("mock-test-owned", "/orders", nil, models.ConsumeReuse)
		workerSameURL := mk("mock-worker-shared", "/shared", nil, models.ConsumeCursorSaturate)
		testSameURL := mk("mock-test-shared", "/shared", nil, models.ConsumeReuse)
		db := &workerMovedMockDb{
			perTest: []*models.Mock{testOwned, workerSameURL, testSameURL},
			worker:  map[string]bool{"mock-worker-shared": true},
			staged:  7,
		}
		// Test-owned mock alone: must not match.
		if got, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/orders", nil), db, integrations.NewCallRound(7, nil), nil, nil, nil, true); err != nil || got != nil {
			t.Fatalf("test-owned mock served by worker fallback: got=%v err=%v", got, err)
		}
		// Shared URL that the current test ALSO owns: ownCall guard must refuse worker fallback!
		if got, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/shared", nil), db, integrations.NewCallRound(7, nil), nil, nil, nil, true); err != nil || got != nil {
			t.Fatalf("worker fallback stole URL owned by current test: got=%v err=%v", got, err)
		}
	})

	t.Run("counter: cannot serve across staging epoch change or drifted request", func(t *testing.T) {
		statusMk := mk("mock-worker-status", "/status", nil, models.ConsumeCursorSaturate)
		db := &workerMovedMockDb{
			perTest: []*models.Mock{statusMk},
			worker:  map[string]bool{"mock-worker-status": true},
			staged:  8, // staged moved from 7 -> 8!
		}
		if got, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/status", nil), db, integrations.NewCallRound(7, nil), nil, nil, nil, true); err != nil || got != nil {
			t.Fatalf("served across staging epoch move (7->8): got=%v err=%v", got, err)
		}
		// Same staging epoch, drifted header: must not serve.
		if got, err := h.serveExactWorkerOnMovedRound(context.Background(), reqOf("/status", map[string]string{"X-Drift": "changed"}), db, integrations.NewCallRound(8, nil), nil, nil, nil, true); err != nil || got != nil {
			t.Fatalf("drifted worker call served: got=%v err=%v", got, err)
		}
	})
}
