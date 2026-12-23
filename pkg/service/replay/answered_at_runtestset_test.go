package replay

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
)

// answerTimingHooks answers every request as the partial-run harness does,
// noting when each request reached the app (reached, one per try) and when
// each answer left it (returned). It answers the tests named in slowStream with
// a stream that keeps the reader waiting before its body, noting when the
// stream's body was handed over (streamed), and resets the first try of the
// tests named in reset, as docker's userland proxy does to a connection it has
// just accepted, so the replayer sends them again.
type answerTimingHooks struct {
	prHooks
	slowStream map[string]bool
	reset      map[string]bool
	mu         sync.Mutex
	reached    map[string][]time.Time
	returned   map[string]time.Time
	streamed   map[string]time.Time
}

// reach notes a try of name reaching the app, and reports whether it is the
// first.
func (h *answerTimingHooks) reach(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reached[name] = append(h.reached[name], time.Now().UTC())
	return len(h.reached[name]) == 1
}

func (h *answerTimingHooks) note(m map[string]time.Time, name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m[name] = time.Now().UTC()
}

func (h *answerTimingHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	if first := h.reach(tc.Name); first && h.reset[tc.Name] {
		return nil, io.ErrUnexpectedEOF
	}
	if h.slowStream[tc.Name] {
		defer h.note(h.returned, tc.Name)
		return &pkg.StreamingHTTPResponse{
			StatusCode:   tc.HTTPResp.StatusCode,
			Header:       tc.HTTPResp.Header,
			Reader:       io.NopCloser(&slowBody{body: strings.NewReader(tc.HTTPResp.Body + "\n"), wait: 30 * time.Millisecond, done: func() { h.note(h.streamed, tc.Name) }}),
			StreamConfig: pkg.DetectHTTPStreamConfig(tc, nil),
		}, nil
	}
	resp, err := h.prHooks.SimulateRequest(ctx, tc, testSetID)
	h.note(h.returned, tc.Name)
	return resp, err
}

// slowBody waits before its first read, and calls done as it hands over the
// last byte of its body.
type slowBody struct {
	body     *strings.Reader
	wait     time.Duration
	waited   bool
	done     func()
	finished bool
}

func (b *slowBody) Read(p []byte) (int, error) {
	if !b.waited {
		b.waited = true
		time.Sleep(b.wait)
	}
	n, err := b.body.Read(p)
	if b.body.Len() == 0 && !b.finished {
		b.finished = true
		b.done()
	}
	return n, err
}

// AnsweredAt is when the replayer held the app's whole answer: it is set on
// every test the app answered, never before the answer left the app, and, for
// a stream, never before the stream's body was read to its end — the stream's
// headers arrive long before. SentAt is when the request went out: before it
// reached the app, and, for a request reset and sent again, before its first
// try, so [SentAt, AnsweredAt] holds every try. A test the app gave no answer
// to has neither.
func TestRunTestSetStampsWhenTheAppsAnswerWasWhole(t *testing.T) {
	h := newPartialRunHarness(t, 4, 0)
	h.streaming("test-3")
	hooks := &answerTimingHooks{
		prHooks:    prHooks{simErr: map[string]error{"test-2": errors.New("connection refused")}},
		slowStream: map[string]bool{"test-3": true},
		reset:      map[string]bool{"test-4": true},
		reached:    map[string][]time.Time{},
		returned:   map[string]time.Time{},
		streamed:   map[string]time.Time{},
	}
	h.replayer.hookImpl = hooks
	before := time.Now().UTC()
	h.run(t)
	after := time.Now().UTC()

	got := map[string]models.TestResult{}
	for _, res := range h.report.results {
		got[res.TestCaseID] = res
	}
	for _, name := range []string{"test-1", "test-3", "test-4"} {
		res, ok := got[name]
		if !ok {
			t.Fatalf("%s has no result", name)
		}
		if res.AnsweredAt.IsZero() {
			t.Fatalf("%s: the app answered, but its result has no AnsweredAt", name)
		}
		if res.AnsweredAt.Before(before) || res.AnsweredAt.After(after) {
			t.Fatalf("%s: AnsweredAt %v is outside the run [%v, %v]", name, res.AnsweredAt, before, after)
		}
		if returned := hooks.returned[name]; res.AnsweredAt.Before(returned) {
			t.Fatalf("%s: AnsweredAt %v is before the app's answer left it (%v)", name, res.AnsweredAt, returned)
		}
		if res.SentAt.IsZero() {
			t.Fatalf("%s: the request was sent and answered, but its result has no SentAt", name)
		}
		if first := hooks.reached[name][0]; res.SentAt.After(first) {
			t.Fatalf("%s: SentAt %v is after the request's first try reached the app (%v)", name, res.SentAt, first)
		}
		if res.SentAt.After(res.AnsweredAt) {
			t.Fatalf("%s: SentAt %v is after AnsweredAt %v", name, res.SentAt, res.AnsweredAt)
		}
	}
	if tries := len(hooks.reached["test-4"]); tries != 2 {
		t.Fatalf("precondition: test-4 reached the app %d time(s); want 2 (reset, then sent again)", tries)
	}
	streamed, ok := hooks.streamed["test-3"]
	if !ok {
		t.Fatalf("precondition: the stream of test-3 was never read to its end")
	}
	if res := got["test-3"]; res.AnsweredAt.Before(streamed) {
		t.Fatalf("test-3: AnsweredAt %v is before its stream was read to its end (%v): a call the app made while it streamed would read as made after the answer", res.AnsweredAt, streamed)
	}
	res, ok := got["test-2"]
	if !ok {
		t.Fatalf("test-2 has no result")
	}
	if !res.AnsweredAt.IsZero() || !res.SentAt.IsZero() {
		t.Fatalf("test-2: the app gave no answer, but its result has AnsweredAt %v, SentAt %v", res.AnsweredAt, res.SentAt)
	}
}
