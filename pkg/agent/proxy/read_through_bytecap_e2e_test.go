package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpitg "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// readThroughSnapshot is a copy of readThroughStore's accounting and memo
// state taken under their locks, so the test asserts on a consistent view
// without holding either lock while formatting a failure.
type readThroughSnapshot struct {
	mocks     []*models.Mock
	keys      []string
	byKey     map[string]*models.Mock
	byName    map[string]*models.Mock
	digests   map[string]string
	bytes     int64
	memoBytes int64
	memoCount int
	memoSum   int64
}

func snapshotReadThrough(mm *MockManager) readThroughSnapshot {
	mm.treesMu.RLock()
	s := readThroughSnapshot{
		mocks:   append([]*models.Mock(nil), mm.readThrough.order...),
		keys:    append([]string(nil), mm.readThrough.orderKeys...),
		byKey:   make(map[string]*models.Mock, len(mm.readThrough.byKey)),
		byName:  make(map[string]*models.Mock, len(mm.readThrough.byName)),
		digests: make(map[string]string, len(mm.readThrough.respDigest)),
		bytes:   mm.readThrough.bytes,
	}
	for k, v := range mm.readThrough.byKey {
		s.byKey[k] = v
	}
	for k, v := range mm.readThrough.byName {
		s.byName[k] = v
	}
	for k, v := range mm.readThrough.respDigest {
		s.digests[k] = v
	}
	mm.treesMu.RUnlock()

	mm.readThrough.memo.mu.Lock()
	s.memoBytes = mm.readThrough.memo.totalBytes
	s.memoCount = len(mm.readThrough.memo.entries)
	for _, e := range mm.readThrough.memo.entries {
		s.memoSum += e.bytes
	}
	mm.readThrough.memo.mu.Unlock()
	return s
}

// assertConsistent checks the byte budget and the index/FIFO/accounting
// invariants that eviction must preserve.
func (s readThroughSnapshot) assertConsistent(t *testing.T) {
	t.Helper()
	if s.bytes < 0 {
		t.Fatalf("readThrough.bytes = %d, want >= 0", s.bytes)
	}
	if s.bytes > models.DefaultReadThroughMaxBytes {
		t.Fatalf("readThrough.bytes = %d (> %d)", s.bytes, models.DefaultReadThroughMaxBytes)
	}
	var sum int64
	for _, mk := range s.mocks {
		sum += estimateReadThroughMockBytes(mk)
	}
	if sum != s.bytes {
		t.Fatalf("readThrough.bytes = %d, but staged entries estimate to %d", s.bytes, sum)
	}
	if len(s.mocks) != len(s.keys) {
		t.Fatalf("order len = %d, orderKeys len = %d; want equal", len(s.mocks), len(s.keys))
	}
	if len(s.byKey) != len(s.mocks) {
		t.Fatalf("byKey len = %d, order len = %d; want equal", len(s.byKey), len(s.mocks))
	}
	if len(s.byName) != len(s.mocks) {
		t.Fatalf("byName len = %d, order len = %d; want equal", len(s.byName), len(s.mocks))
	}
	if len(s.digests) != len(s.byKey) {
		t.Fatalf("respDigest len = %d, byKey len = %d; want equal", len(s.digests), len(s.byKey))
	}
	for i, mk := range s.mocks {
		if got := s.byKey[s.keys[i]]; got != mk {
			t.Fatalf("order[%d] (%s) is not byKey[%q]", i, mk.Name, s.keys[i])
		}
		if got := s.byName[mk.Name]; got != mk {
			t.Fatalf("order[%d] (%s) is not byName[%s]", i, mk.Name, mk.Name)
		}
		if _, ok := s.digests[s.keys[i]]; !ok {
			t.Fatalf("byKey key %q has no respDigest", s.keys[i])
		}
	}
	if s.memoBytes < 0 || s.memoBytes > maxReadThroughMemoBytes {
		t.Fatalf("memo.totalBytes = %d, want in [0, %d]", s.memoBytes, maxReadThroughMemoBytes)
	}
	if s.memoCount > maxReadThroughMemoEntries {
		t.Fatalf("memo entries = %d (> %d)", s.memoCount, maxReadThroughMemoEntries)
	}
	if s.memoSum != s.memoBytes {
		t.Fatalf("memo.totalBytes = %d, but entries sum to %d", s.memoBytes, s.memoSum)
	}
}

// memoPinned reports whether readThroughMemo still holds an entry for mk,
// i.e. whether an evicted mock's payload is still anchored by the memo.
func memoPinned(mm *MockManager, mk *models.Mock) bool {
	key, ok := makeReadThroughMemoKey(mk)
	if !ok {
		return false
	}
	mm.readThrough.memo.mu.Lock()
	_, pinned := mm.readThrough.memo.entries[key]
	mm.readThrough.memo.mu.Unlock()
	return pinned
}

// liveReadHTTP is the request a replayer sees for a read-through HTTP mock
// staged by rtTestHTTPMock (same host, method, path and canonical headers).
func liveReadHTTP(path string) *models.Mock {
	return &models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"destAddr": "cfg.internal:8080"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://cfg.internal:8080" + path,
				Header: map[string]string{"Host": "cfg.internal:8080"},
			},
		},
	}
}

// TestReadThroughByteCapEvictionEndToEnd stages more large read-through mocks
// than the session byte budget holds, then replays against the real
// MockManager/heldScope/scopedMockDb/HTTP parser path:
//   - the newest entries (the surviving suffix) keep serving, repeatedly;
//   - the oldest entries are evicted and fall back to normal matching, which
//     holds none of them, so they miss for the rest of the session and the
//     HTTP parser answers 502;
//   - a plain per-test recording stays in the normal matching pool, untouched
//     by read-through byte churn;
//   - the store's byte total, FIFO, indexes, response digests and the memo's
//     own budget stay consistent through eviction, serves and later stagings.
func TestReadThroughByteCapEvictionEndToEnd(t *testing.T) {
	logger := zap.NewNop()
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), logger)
	defer mm.Close()

	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	const (
		rtCount  = 6
		bodySize = 7 << 20 // 6 x ~7 MiB > 32 MiB budget
	)
	pad := strings.Repeat("x", bodySize)
	rts := make([]*models.Mock, 0, rtCount)
	for i := 0; i < rtCount; i++ {
		body := fmt.Sprintf(`{"idx":%d,"pad":%q}`, i, pad)
		mk := rtTestHTTPMock("", fmt.Sprintf("/v1/blob/%d", i), body, t0.Add(time.Duration(i)*time.Millisecond))
		// HTTP/1.1 with a declared length, as a recorded answer has: the
		// parser recomputes the value, it only needs the header to exist.
		mk.Spec.HTTPReq.ProtoMajor, mk.Spec.HTTPReq.ProtoMinor = 1, 1
		mk.Spec.HTTPResp.Header["Content-Length"] = strconv.Itoa(len(body))
		rts = append(rts, mk)
	}

	// A plain per-test recording is the control: read-through byte churn must
	// neither evict nor hide it from normal matching.
	kept := &models.Mock{
		Version: models.Version("api.keploy.io/v1beta2"),
		Name:    "normal-kept",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "destAddr": "cfg.internal:8080"},
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://cfg.internal:8080/v1/kept", Header: map[string]string{"Host": "cfg.internal:8080"}},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"kept":true}`},
			ReqTimestampMock: t0.Add(10 * time.Millisecond),
			ResTimestampMock: t0.Add(11 * time.Millisecond),
		},
	}
	kept.DeriveLifetime()
	kept.TestModeInfo.IsFiltered = true
	kept.Spec.HTTPReq.ProtoMajor, kept.Spec.HTTPReq.ProtoMinor = 1, 1
	kept.Spec.HTTPResp.Header = map[string]string{"Content-Length": strconv.Itoa(len(kept.Spec.HTTPResp.Body))}

	mm.SetMocksWithWindow(append([]*models.Mock{kept}, rts...), nil, t0, t0.Add(time.Minute))

	// Expected survivors: the largest newest suffix the store's own estimate
	// says fits the budget. Deriving it keeps the assertion tied to the cap.
	ests := make([]int64, rtCount)
	for i, mk := range rts {
		ests[i] = estimateReadThroughMockBytes(mk)
	}
	firstRetained := rtCount
	var tail int64
	for firstRetained > 0 {
		e := ests[firstRetained-1]
		if tail+e > models.DefaultReadThroughMaxBytes {
			break
		}
		tail += e
		firstRetained--
	}
	if firstRetained == 0 || firstRetained == rtCount {
		t.Fatalf("fixture must force partial eviction, retained from %d of %d (tail %d bytes)", firstRetained, rtCount, tail)
	}

	snap := snapshotReadThrough(mm)
	snap.assertConsistent(t)
	if want := rtCount - firstRetained; len(snap.mocks) != want {
		t.Fatalf("retained %d read-through entries, want %d", len(snap.mocks), want)
	}
	for i, mk := range snap.mocks {
		if mk != rts[firstRetained+i] {
			t.Fatalf("retained[%d] = %s, want %s (FIFO must keep the newest suffix)", i, mk.Name, rts[firstRetained+i].Name)
		}
	}
	for i := 0; i < firstRetained; i++ {
		if memoPinned(mm, rts[i]) {
			t.Fatalf("evicted %s is still anchored by readThroughMemo", rts[i].Name)
		}
	}

	call := integrations.MarkCallRound(mm)
	held, restaged := integrations.HoldToRound(mm, call)
	if restaged() {
		t.Fatal("freshly held round must not be restaged")
	}

	// Surviving entries serve repeatedly from the read-through tier.
	initial := mm.ServedCounts()
	for i := firstRetained; i < rtCount; i++ {
		live := liveReadHTTP(fmt.Sprintf("/v1/blob/%d", i))
		for attempt := 1; attempt <= 2; attempt++ {
			got, ok := integrations.MatchReadThrough(held, live)
			if !ok || got == nil || got.Name != rts[i].Name {
				t.Fatalf("survivor %d serve #%d = (%v, %v), want %s", i, attempt, got, ok, rts[i].Name)
			}
		}
	}

	// Evicted entries fall back to normal matching: the normal tiers never
	// hold read-through mocks, so they miss, repeatedly, and record nothing.
	before := mm.ServedCounts()
	for i := 0; i < firstRetained; i++ {
		live := liveReadHTTP(fmt.Sprintf("/v1/blob/%d", i))
		for attempt := 1; attempt <= 2; attempt++ {
			if got, ok := integrations.MatchReadThrough(held, live); ok || got != nil {
				t.Fatalf("evicted %d serve #%d = (%v, %v), want miss", i, attempt, got, ok)
			}
		}
	}
	after := mm.ServedCounts()
	for i := 0; i < firstRetained; i++ {
		if after[rts[i].Name] != before[rts[i].Name] {
			t.Fatalf("evicted %s recorded a serve: %d -> %d", rts[i].Name, before[rts[i].Name], after[rts[i].Name])
		}
	}
	for i := firstRetained; i < rtCount; i++ {
		if got := after[rts[i].Name] - initial[rts[i].Name]; got != 2 {
			t.Fatalf("survivor %s served %d times, want 2", rts[i].Name, got)
		}
	}

	scoped := &scopedMockDb{MockMemDb: held}
	perTest, err := mm.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow: %v", err)
	}
	keptInPool := false
	for _, mk := range perTest {
		if mk.IsReadThrough() {
			t.Fatalf("read-through mock %s leaked into the normal per-test pool", mk.Name)
		}
		if mk.Name == kept.Name {
			keptInPool = true
		}
	}
	if !keptInPool {
		t.Fatal("plain per-test recording disappeared from the normal pool")
	}
	session, err := scoped.GetSessionMocksInWindow(t0, t0.Add(time.Minute))
	if err != nil {
		t.Fatalf("GetSessionMocksInWindow: %v", err)
	}
	for _, mk := range session {
		if mk.IsReadThrough() {
			t.Fatalf("read-through mock %s leaked into the session pool", mk.Name)
		}
	}
	startup, err := scoped.GetStartupMocksByKind(models.HTTP)
	if err != nil {
		t.Fatalf("GetStartupMocksByKind(HTTP): %v", err)
	}
	for _, mk := range startup {
		if mk.IsReadThrough() {
			t.Fatalf("read-through mock %s leaked into the startup pool", mk.Name)
		}
	}

	// End-to-end through the HTTP replay parser: a surviving read-through
	// entry answers 200 with its payload, while an evicted one falls through
	// to normal matching, which holds none of it, and is answered 502.
	parser := httpitg.New(logger)
	dst := &models.ConditionalDstCfg{Addr: "cfg.internal:8080", Port: 8080}
	replayOne := func(rawReq string) (int, string) {
		t.Helper()
		clientEnd, proxyEnd := net.Pipe()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- parser.MockOutgoing(ctx, proxyEnd, dst, held, models.OutgoingOptions{DstCfg: dst})
		}()
		if _, err := clientEnd.Write([]byte(rawReq)); err != nil {
			t.Fatalf("write replay request: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(clientEnd), nil)
		if err != nil {
			t.Fatalf("read replay response: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = clientEnd.Close()
		_ = proxyEnd.Close()
		<-done
		return resp.StatusCode, string(body)
	}
	rawGet := func(path string) string {
		return "GET " + path + " HTTP/1.1\r\nHost: cfg.internal:8080\r\nConnection: close\r\n\r\n"
	}

	survivorPath := fmt.Sprintf("/v1/blob/%d", rtCount-1)
	if code, body := replayOne(rawGet(survivorPath)); code != 200 || !strings.Contains(body, fmt.Sprintf(`"idx":%d`, rtCount-1)) {
		t.Fatalf("surviving read-through %s = (%d, %d-byte body), want 200 with its payload", survivorPath, code, len(body))
	}
	evictedPath := "/v1/blob/0"
	if code, _ := replayOne(rawGet(evictedPath)); code != 502 {
		t.Fatalf("evicted read-through %s = %d, want 502 fallback miss", evictedPath, code)
	}

	// A later staging keeps the same bounded state: no evicted entry comes
	// back, survivors keep serving, and the new entry joins the budget.
	extra := rtTestHTTPMock("", "/v1/extra", `{"extra":true}`, t0.Add(2*time.Minute))
	mm.SetMocksWithWindow([]*models.Mock{extra}, nil, t0.Add(time.Minute), t0.Add(2*time.Minute))
	call = integrations.MarkCallRound(mm)
	held, restaged = integrations.HoldToRound(mm, call)
	if restaged() {
		t.Fatal("freshly held round after restaging must not be restaged")
	}
	snap = snapshotReadThrough(mm)
	snap.assertConsistent(t)
	for i := 0; i < firstRetained; i++ {
		if got, ok := integrations.MatchReadThrough(held, liveReadHTTP(fmt.Sprintf("/v1/blob/%d", i))); ok || got != nil {
			t.Fatalf("evicted %d resurrected by a later staging: (%v, %v)", i, got, ok)
		}
	}
	for i := firstRetained; i < rtCount; i++ {
		if got, ok := integrations.MatchReadThrough(held, liveReadHTTP(fmt.Sprintf("/v1/blob/%d", i))); !ok || got == nil {
			t.Fatalf("survivor %d stopped serving after a later staging: (%v, %v)", i, got, ok)
		}
	}
	if got, ok := integrations.MatchReadThrough(held, liveReadHTTP("/v1/extra")); !ok || got == nil || got.Name != extra.Name {
		t.Fatalf("newly staged read-through entry = (%v, %v), want %s", got, ok, extra.Name)
	}
}
