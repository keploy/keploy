package http

import (
	"bytes"
	"context"
	nethttp "net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type countingRecordedSetDB struct {
	*outsideConsumeMockDb
	recGen     uint64
	allMocks   []*models.Mock
	kept       map[any]any
	rangeCalls atomic.Int64
	loadCalls  atomic.Int64
}

func (d *countingRecordedSetDB) RecordedSetGen() uint64 { return d.recGen }

func (d *countingRecordedSetDB) Keep(slot any, mk func() any) (any, bool) {
	if d.kept == nil {
		d.kept = make(map[any]any)
	}
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := mk()
	d.kept[slot] = v
	return v, true
}

func (d *countingRecordedSetDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != models.HTTP {
		return true, nil
	}
	d.rangeCalls.Add(1)
	for _, m := range d.allMocks {
		mk := m
		if !visit(mk.Name, func() (*models.Mock, error) {
			d.loadCalls.Add(1)
			return mk, nil
		}) {
			break
		}
	}
	return true, nil
}

func TestMarkedBackgroundCallNotRefusedByUnstartedTest(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := New(zap.NewNop()).(*HTTP)

	makeMetric := func(name, body string, ts time.Time) *models.Mock {
		m := makeSoleOwnWritePostMock(name, "/v1/metrics", "x", "x", ts)
		m.Spec.HTTPReq.Body = body
		m.Spec.HTTPResp.Body = `{"ok":true}`
		m.Spec.ReqBodyNoise = map[string][]string{"body.inflight": nil}
		return m
	}

	mBg0 := makeMetric("bg-0", `{"host":"web-1","inflight":0}`, t0)
	mBg1 := makeMetric("bg-1", `{"host":"web-1","inflight":1}`, t0.Add(time.Second))
	mT2 := makeMetric("t2-3", `{"host":"web-1","inflight":3}`, t0.Add(20*time.Second))

	db := &exactLiteralBegunMockDb{
		soleOwnWriteTestMockDb: soleOwnWriteTestMockDb{
			filtered: []*models.Mock{mBg0, mBg1},
			allMocks: []*models.Mock{mBg0, mBg1, mT2},
			openTest: "tc-1",
			ownNames: map[string]bool{},
		},
		begunNames: map[string]bool{},
		poolNames:  map[string]bool{"bg-0": true, "bg-1": true},
	}

	body := `{"host":"web-1","inflight":3}`
	r, err := nethttp.NewRequest(nethttp.MethodPost, "http://127.0.0.1:8097/v1/metrics", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	r.Host = "127.0.0.1:8097"
	r.Header.Set("Host", "127.0.0.1:8097")
	r.Header.Set("Content-Type", "application/json")
	in := &req{method: nethttp.MethodPost, url: r.URL, header: r.Header, body: []byte(body)}
	ctx := context.WithValue(context.Background(), ownedKey{}, func(m *models.Mock) bool { return false })
	n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)

	served, diag, retry, err := h.strictServeKnown(ctx, in, []*models.Mock{mBg0, mBg1}, []*models.Mock{mBg0, mBg1}, db, n, true, false, false, true)
	if err != nil || retry || diag != nil || served == nil {
		t.Fatalf("marked background call inside tc-1 must serve bg fit, got served=%v diag=%v retry=%v err=%v", served, diag, retry, err)
	}
	if served.Name == "t2-3" {
		t.Fatalf("must never steal unstarted test 2 recording t2-3")
	}
}

func TestUnmarkedContentChangeInsideTestStaysRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := New(zap.NewNop()).(*HTTP)

	makeUnmarked := func(name, body, resp string, ts time.Time) *models.Mock {
		m := makeSoleOwnWritePostMock(name, "/v1/metrics", "x", "x", ts)
		m.Spec.HTTPReq.Body = body
		m.Spec.HTTPResp.Body = resp
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.Consume = models.ConsumeReuse
		return m
	}

	mBg0 := makeUnmarked("bg-0", `{"host":"web-1","inflight":0}`, `{"ok":true}`, t0)
	mBg1 := makeUnmarked("bg-1", `{"host":"web-1","inflight":1}`, `{"ok":true}`, t0.Add(time.Second))
	mT2 := makeUnmarked("t2-3", `{"host":"web-1","inflight":3}`, `{"ok":true}`, t0.Add(20*time.Second))
	mT2.TestModeInfo.Lifetime = models.LifetimePerTest
	mT2.TestModeInfo.Consume = models.ConsumeCursorSaturate

	db := &exactLiteralBegunMockDb{
		soleOwnWriteTestMockDb: soleOwnWriteTestMockDb{
			filtered: []*models.Mock{mBg0, mBg1},
			allMocks: []*models.Mock{mBg0, mBg1, mT2},
			openTest: "tc-1",
			ownNames: map[string]bool{},
		},
		begunNames: map[string]bool{},
		poolNames:  map[string]bool{"bg-0": true, "bg-1": true},
	}

	body := `{"host":"web-1","inflight":3}`
	r, err := nethttp.NewRequest(nethttp.MethodPost, "http://127.0.0.1:8097/v1/metrics", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	r.Host = "127.0.0.1:8097"
	r.Header.Set("Host", "127.0.0.1:8097")
	r.Header.Set("Content-Type", "application/json")
	in := &req{method: nethttp.MethodPost, url: r.URL, header: r.Header, body: []byte(body)}
	ctx := context.WithValue(context.Background(), ownedKey{}, func(m *models.Mock) bool { return false })
	n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)

	served, _, retry, err := h.strictServeKnown(ctx, in, []*models.Mock{mBg0, mBg1}, []*models.Mock{mBg0, mBg1}, db, n, true, false, false, true)
	if err != nil || retry || served != nil {
		t.Fatalf("unmarked content change inside test must stay refused, got served=%v err=%v", served, err)
	}
}

func TestOutsideExactLookupUsesPerSetIndex(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const totalMocks = 2000
	all := make([]*models.Mock, 0, totalMocks)
	for i := 0; i < totalMocks; i++ {
		m := makeHTTPUnitMock("ingest-"+time.Duration(i).String(), nethttp.MethodPost, "http://ingest.local/ingest",
			map[string]string{"Host": "ingest.local", "Content-Type": "application/json"},
			`{"ts":"2026-12-26T10:00:00Z","seq":`+string(rune('0'+(i%10)))+`,"pad":`+time.Duration(i).String()+`}`,
			models.LifetimeSession, t0.Add(time.Duration(i)*time.Millisecond))
		m.Spec.HTTPResp.Body = `{"ok":true}`
		all = append(all, m)
	}
	db := &countingRecordedSetDB{
		outsideConsumeMockDb: &outsideConsumeMockDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		},
		recGen:   1,
		allMocks: all,
	}

	u, _ := url.Parse("http://ingest.local/ingest")
	live := destination{host: "ingest.local"}
	for i := 0; i < 10; i++ {
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"ingest.local"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"ts":"2026-12-26T19:00:0` + string(rune('0'+i)) + `Z","seq":99999}`),
		}
		_ = findAllExactHTTPMatchesInRecordedSet(db, in, live)
	}
	if got := db.rangeCalls.Load(); got > 1 {
		t.Fatalf("expected <= 1 RangeRecordedSet scan for 10 changed outside writes, got %d scans (%d loads)", got, db.loadCalls.Load())
	}
}
