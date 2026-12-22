package models

import (
	"container/heap"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A test set's mappings derived from its recorded test windows: what a
// recording made without --sync maps each test to (design v14 row S3), and
// what each test owns in a replay of a set with no mappings.yaml, which the
// replay never writes.

// RecordedWindow is the window a recorded test case opens when it runs: its
// [request, response] span, for an HTTP or a gRPC test case. A test case of any
// other kind opens none: its Start is zero.
func RecordedWindow(tc *TestCase) TestWindow {
	if tc == nil {
		return TestWindow{}
	}
	w := TestWindow{TestCase: tc.Name, Clock: tc.Origin.clock()}
	switch tc.Kind {
	case HTTP:
		w.Start, w.End = tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp
		w.HTTPMethod = string(tc.HTTPReq.Method)
		w.HTTPPath, w.HTTPPort = httpPathAndPort(tc.HTTPReq.URL, tc.AppPort, "")
	case GRPC_EXPORT:
		w.Start, w.End = tc.GrpcReq.Timestamp, tc.GrpcResp.Timestamp
	}
	return w
}

// WindowedMock is what the window derivation reads of one recorded mock.
type WindowedMock struct {
	Name string
	Kind Kind
	// At is when its request was recorded, and Res when its response was; a
	// mock without At is in no window.
	At, Res time.Time
	// Place is where it sits in the recording (PlaceOf): At, or Res for a
	// mock placed at its answer. The window that holds it owns it.
	Place time.Time
	// TestMock says a test may own it: a data-plane mock that is no answer
	// the client never read (OutsideTestScopes) and that no async lane
	// serves. An async lane's mocks are served in their lane's recorded order
	// whichever test is open, so no test owns one.
	TestMock bool
	// InFlight says the in-flight rule applies to it (InFlightEligible): sent
	// in the gap before a test and answered at or after its start, it is that
	// test's.
	InFlight bool
	// Idle says its parser declares its recorded answer idle (IsIdleAnswer):
	// an answer a worker's poll gets while its dependency has nothing, which
	// no test owns wherever it was recorded.
	Idle bool
	// ConsumerLoop is the mock's registered consumer-loop role
	// (ConsumerLoopOf), paired with ConsumerClient (client identity). When
	// DeriveWindowMappingsWith sees a proven background consumer loop, its
	// bookkeeping calls (ConsumerLoopBookkeeping) are placed in the worker
	// scope as Optional rather than charged to an overlapping HTTP/gRPC test
	// window. Data polls stay placed at their recorded answer and required
	// there.
	ConsumerLoop   ConsumerLoopRole
	ConsumerClient string
	// Clock names the clock At is on: the mock's Origin.Clock, "" for an
	// untrusted stamp. WriteKind is its write kind, by its parser's registration
	// (WriteKindOf): "" for no by-kind write. Both come with the mock's origin,
	// which only a record writes: a mock without one has neither, and its parser
	// is not asked. Only acts on either.
	Clock     string
	WriteKind string
	// Comm and Exe are the process that made the call (Origin.Comm, Exe), for
	// the line that says why it was routed; "" when its origin names none.
	// Unnamed and PID say why its origin names none (Origin.Unnamed, PID),
	// which that line says instead (Process).
	Comm, Exe string
	Unnamed   string
	PID       uint32
	// HTTPMethod, HTTPPath, and HTTPPort identify the outgoing HTTP call so a
	// self-call to the app's own listener is not misattributed as an in-flight
	// call made by the very incoming test request it triggered.
	HTTPMethod string
	HTTPPath   string
	HTTPPort   uint16
}

// Process names the process that made the call as a log line does
// (Origin.ProcessText): "" when its origin names none.
func (m WindowedMock) Process() string {
	o := Origin{Comm: m.Comm, Exe: m.Exe, Unnamed: m.Unnamed, PID: m.PID}
	return o.ProcessText()
}

// FileProcess names it as a committed reason line does
// (Origin.FileProcessText): no kernel pid.
func (m WindowedMock) FileProcess() string {
	o := Origin{Comm: m.Comm, Exe: m.Exe, Unnamed: m.Unnamed, PID: m.PID}
	return o.FileProcessText()
}

// NewWindowedMock is m as the window derivation reads it.
func NewWindowedMock(m *Mock) WindowedMock {
	cl := ConsumerLoopOf(m)
	w := WindowedMock{
		Name:           m.Name,
		Kind:           m.Kind,
		At:             m.Spec.ReqTimestampMock,
		Res:            m.Spec.ResTimestampMock,
		Place:          PlaceOf(m),
		TestMock:       !m.OutsideTestScopes() && !m.IsAsync() && !m.IsReadThrough(),
		InFlight:       InFlightEligible(m),
		Idle:           IsIdleAnswer(m),
		ConsumerLoop:   cl.Role,
		ConsumerClient: cl.ClientID,
		Clock:          m.Origin.clock(),
	}
	if m.Origin != nil {
		w.WriteKind, _ = WriteKindOf(m)
		w.Comm, w.Exe = m.Origin.Comm, m.Origin.Exe
		w.Unnamed, w.PID = m.Origin.Unnamed, m.Origin.PID
	}
	if m.Kind == HTTP {
		var rawURL string
		if m.Spec.HTTPReq != nil {
			w.HTTPMethod = string(m.Spec.HTTPReq.Method)
			rawURL = m.Spec.HTTPReq.URL
		} else if summary := MockSummaryFromSpec(m); summary != "" {
			if method, rest, ok := strings.Cut(summary, " "); ok {
				w.HTTPMethod = method
				rawURL = rest
			}
		}
		destAddr := ""
		if m.Spec.Metadata != nil {
			destAddr = m.Spec.Metadata["destAddr"]
		}
		w.HTTPPath, w.HTTPPort = httpPathAndPort(rawURL, 0, destAddr)
	}
	return w
}

func httpPathAndPort(rawURL string, explicitPort uint16, destAddr string) (string, uint16) {
	var path string
	port := explicitPort
	if u, err := url.Parse(rawURL); err == nil && u != nil {
		path = u.Path
		if port == 0 {
			if p := u.Port(); p != "" {
				if n, err := strconv.ParseUint(p, 10, 16); err == nil {
					port = uint16(n)
				}
			}
		}
	}
	if port == 0 && destAddr != "" {
		if _, p, err := net.SplitHostPort(destAddr); err == nil {
			if n, err := strconv.ParseUint(p, 10, 16); err == nil {
				port = uint16(n)
			}
		}
	}
	return path, port
}

// isSelfCallMirror reports whether outgoing HTTP mock m is the client half of
// incoming HTTP test window w (same port, method, and path, and answered at or
// after w ended). A startup self-check to the app's own port must stay in the
// worker scope rather than being attributed to the incoming test it triggered.
func (m WindowedMock) isSelfCallMirror(w TestWindow) bool {
	if m.Kind != HTTP || m.HTTPPort == 0 || m.HTTPPort != w.HTTPPort {
		return false
	}
	if m.HTTPMethod == "" || m.HTTPMethod != w.HTTPMethod || m.HTTPPath != w.HTTPPath {
		return false
	}
	if m.Res.IsZero() || w.End.IsZero() {
		return false
	}
	return !m.Res.Before(w.End)
}

// placed is where m sits: its Place, or At for one built without it.
func (m WindowedMock) placed() time.Time {
	if m.Place.IsZero() {
		return m.At
	}
	return m.Place
}

// entry is the mock as a mapping lists it.
func (m WindowedMock) entry() MockEntry {
	return m.entryIn("")
}

// entryIn is the mock as a mapping lists it, in concurrency group group ("" for
// none: recorded while one window was open).
func (m WindowedMock) entryIn(group string) MockEntry {
	return MockEntry{
		Group:            group,
		Name:             m.Name,
		Kind:             string(m.Kind),
		Timestamp:        m.At.Unix(),
		ReqTimestampMock: FormatMockTimestamp(m.At),
		ResTimestampMock: FormatMockTimestamp(m.Res),
	}
}

// placedAfter is the mock as the worker scope lists it: placed after the
// last non-self-call-mirror window that began before it, or at the set's
// start when none had.
func (m WindowedMock) placedAfter(ws []TestWindow, began int, selfCallWindows []bool) MockEntry {
	e := m.entry()
	for i := began - 1; i >= 0; i-- {
		if i < len(selfCallWindows) && selfCallWindows[i] {
			continue
		}
		e.Place = ws[i].TestCase
		break
	}
	return e
}

// WindowMappings is a test set's mappings derived from its test windows.
type WindowMappings struct {
	// Tests holds one entry per test window, in window order: the test mocks
	// recorded inside it, in recorded order, or none.
	Tests []MappedTestCase
	// Concurrent names, in window order, the tests whose window was open
	// together with another test's while a test mock was recorded: which of
	// them owns that mock was decided by time alone.
	Concurrent []string
	// Groups are the concurrency groups the entries of Tests name
	// (MockEntry.Group), in order of first use: each the windows that
	// contained a test mock's place when more than one did, in window order,
	// every window's test named (Unkept is the writer's to count). The
	// window that opened first lists the mock; any of them may have made
	// it.
	Groups []ConcurrencyGroup
	// Worker is the set's worker scope (Mapping.Worker): the test mocks
	// recorded while no window was open, and the idle answers wherever they
	// were recorded, which no test owns, in recorded order, each placed where
	// its recording holds it (MockEntry.Place): the test whose window began
	// last before it, or the set's start before every window.
	Worker []MockEntry
	// Routed is, under DeriveOptions.RouteInFlightWrites, the in-flight
	// writes the derivation routed to the worker scope rather than to the
	// test they were in flight into, in recorded order: each
	// is also in Worker, at the set's start.
	Routed []RoutedWrite
}

// RoutedWrite is one write DeriveWindowMappingsWith routed to the worker
// scope: the mock as the derivation read it, and the test it was in flight
// into when that test began.
type RoutedWrite struct {
	Mock WindowedMock
	Test string
}

// DeriveOptions are the window derivation's options.
type DeriveOptions struct {
	// RouteInFlightWrites is proven routing at record: a call
	// the in-flight rule gives to the test it was in flight into that is a
	// by-kind write (WindowedMock.WriteKind) whose request was stamped on the
	// clock that test's window start was (equal non-empty Clock), is no
	// test's: it was sent before the test began, so the test did not make it.
	// It goes to the worker scope at the set's start (by-kind answers ignore
	// a place), and is listed in Routed. A call on an untrusted or another
	// clock, a call of any other kind (a long poll among them), and one in
	// flight into the first test (which no gap precedes: it is the start's,
	// the worker scope's, already) are derived as without it. keploy record
	// sets it only for a set it marks for the background rules
	// (RecordedWithS12Routing), which only those rules serve.
	RouteInFlightWrites bool
}

// routes reports whether m, in flight into w, is routed to the worker scope
// (DeriveOptions.RouteInFlightWrites): a by-kind write stamped on w's clock.
func (o DeriveOptions) routes(m WindowedMock, w TestWindow) bool {
	return o.RouteInFlightWrites && m.WriteKind != "" && m.Clock != "" && m.Clock == w.Clock
}

// DeriveWindowMappings gives each test the test mocks recorded inside its
// window: those whose place (WindowedMock.Place: the request time, or the
// answer's for a mock placed at its answer) is in the window's [Start, End].
// A mock placed while no window was open belongs to no test (start-up traffic,
// a call sent and answered between two tests: the worker scope, below),
// except one the in-flight rule applies to (WindowedMock.InFlight) that was
// sent in the gap before a test and answered at or after its start: it was in
// flight when that test began, and is that test's (WindowSchedule.InFlightInto,
// which gives it to neither of two tests that start together). A mock recorded
// while two windows were
// open goes to the one that opened first: the earliest-started window that
// contains it, the window models.WindowSchedule releases it at, and the one
// the sync-mode mock manager gives it when it has nothing else to go by. Time
// alone cannot tell which of them made it, so its entry names the windows that
// contained it, its concurrency group (MockEntry.Group, WindowMappings.Groups),
// from the recorded request and answer times alone: keploy record's full round
// gives it to the test that makes its call. A --sync recording's mock manager
// attributes by request time only, so it gives an in-flight call to no test.
//
// A test mock recorded while no window was open that the in-flight rule gives
// to no test is the set's worker scope (WindowMappings.Worker, the founder's
// D2): the application made it on its own, and whichever window a replay
// makes it in, no test owns it. It is placed where its recording holds it.
//
// So is an idle answer (WindowedMock.Idle, the founder's D4), wherever it was
// recorded, the in-flight rule's window included: how many polls find nothing
// is a matter of timing, not of what a test does, so no test is charged with
// one, and the set's end does not require it either. It is placed after the
// window that began last before it, its own when it was recorded inside one.
//
// A window with no Start is left out; one whose End is missing or before its
// Start ends at its Start. Mocks that are not test mocks are skipped.
func DeriveWindowMappings(windows []TestWindow, mocks []WindowedMock) WindowMappings {
	return DeriveWindowMappingsWith(windows, mocks, DeriveOptions{})
}

// WindowClassifier classifies individual mocks as worker-scope (outside every
// recorded test window, or idle answers) using the exact same rules as
// DeriveWindowMappings, in O(log W) time and O(W) memory where W is the number
// of valid test windows, without buffering mocks in RAM.
type WindowClassifier struct {
	ws    []TestWindow
	sched *WindowSchedule
}

// NewWindowClassifier prepares a streaming worker-scope classifier for windows.
func NewWindowClassifier(windows []TestWindow) *WindowClassifier {
	sched := NewWindowSchedule(windows)
	return &WindowClassifier{ws: sched.windows, sched: sched}
}

// IsWorker reports whether DeriveWindowMappings(windows, ...) would place m in
// WindowMappings.Worker.
func (c *WindowClassifier) IsWorker(m *Mock) bool {
	if c == nil || m == nil {
		return false
	}
	w := NewWindowedMock(m)
	if !w.TestMock || w.At.IsZero() {
		return false
	}
	if w.Idle {
		return true
	}
	at := w.placed()
	next := sort.Search(len(c.ws), func(i int) bool { return c.ws[i].Start.After(at) })
	if next > 0 && !c.sched.maxEnd[next-1].Before(at) {
		sole := -1
		for i := 0; i < next; i++ {
			if !c.ws[i].End.Before(at) {
				if sole >= 0 {
					return false
				}
				sole = i
			}
		}
		if sole >= 0 && w.isSelfCallMirror(c.ws[sole]) {
			return true
		}
		return false
	}
	if w.InFlight && next < len(c.ws) && c.sched.InFlightInto(w.At, w.Res, c.ws[next].Start) && !w.isSelfCallMirror(c.ws[next]) {
		return false
	}
	return true
}

// normalizeWindows drops zero-start windows, clamps missing/inverted Ends to
// Start, and returns them sorted stably by Start.
func normalizeWindows(windows []TestWindow) []TestWindow {
	ws := make([]TestWindow, 0, len(windows))
	for _, w := range windows {
		if w.Start.IsZero() {
			continue
		}
		if w.End.IsZero() || w.End.Before(w.Start) {
			w.End = w.Start
		}
		ws = append(ws, w)
	}
	sort.SliceStable(ws, func(i, j int) bool { return ws[i].Start.Before(ws[j].Start) })
	return ws
}

// normalizeWindowedMocks keeps test mocks with a non-zero At and sorts them
// stably by their placement timestamp.
func normalizeWindowedMocks(mocks []WindowedMock) []WindowedMock {
	ms := make([]WindowedMock, 0, len(mocks))
	for _, m := range mocks {
		if m.TestMock && !m.At.IsZero() {
			ms = append(ms, m)
		}
	}
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].placed().Before(ms[j].placed()) })
	return ms
}

// ProvenBackgroundConsumerClients returns a predicate reporting whether a mock
// is a poll or bookkeeping call of a consumer client proven to run an
// autonomous background consumer loop in this recording (the exact same proof
// DeriveWindowMappingsWith uses: a ConsumerLoopPoll of that (Kind, ClientID)
// recorded strictly outside every recorded test window). It returns false for
// producer publishes, non-consumer mocks, and unproven synchronous consumers.
func ProvenBackgroundConsumerClients(windows []TestWindow, mocks []WindowedMock) func(*Mock) bool {
	ws := normalizeWindows(windows)
	ms := normalizeWindowedMocks(mocks)
	sched := NewWindowSchedule(ws)
	bg := backgroundConsumerClients(ws, ms, sched)
	if len(bg) == 0 {
		return func(*Mock) bool { return false }
	}
	return func(m *Mock) bool {
		if m == nil {
			return false
		}
		cl := ConsumerLoopOf(m)
		if cl.Role != ConsumerLoopPoll && cl.Role != ConsumerLoopBookkeeping {
			return false
		}
		return bg[consumerKey{m.Kind, cl.ClientID}]
	}
}

// DeriveWindowMappingsWith is DeriveWindowMappings with opts.
func DeriveWindowMappingsWith(windows []TestWindow, mocks []WindowedMock, opts DeriveOptions) WindowMappings {
	ws := normalizeWindows(windows)
	ms := normalizeWindowedMocks(mocks)

	sched := NewWindowSchedule(ws)
	bgConsumers := backgroundConsumerClients(ws, ms, sched)
	out := WindowMappings{Tests: make([]MappedTestCase, len(ws))}
	for i, w := range ws {
		out.Tests[i] = MappedTestCase{ID: w.TestCase, Mocks: []MockEntry{}}
	}
	concurrent := make([]bool, len(ws))
	// groupOf names each concurrency group by its windows (groupKey).
	groupOf := map[string]string{}

	// A sweep over the mocks in time order. open holds the windows that have
	// started, in start order: its head, once the windows that ended before
	// the mock are dropped from it, is the earliest-started window containing
	// the mock. ending holds the same windows by end, so that once those that
	// ended before the mock are popped it holds exactly the windows containing
	// it. A window that ended before a mock ended before every later one.
	var open []int
	ending := &windowEnds{ws: ws}
	selfCallWindows := make([]bool, len(ws))
	next := 0
	for _, m := range ms {
		at := m.placed()
		for next < len(ws) && !ws[next].Start.After(at) {
			open = append(open, next)
			heap.Push(ending, next)
			next++
		}
		for len(open) > 0 && ws[open[0]].End.Before(at) {
			open = open[1:]
		}
		for ending.Len() > 0 && ws[ending.idx[0]].End.Before(at) {
			heap.Pop(ending)
		}
		if m.Idle {
			// An idle answer: the worker scope's, inside a window or not.
			out.Worker = append(out.Worker, m.placedAfter(ws, next, selfCallWindows))
			continue
		}
		if bgConsumers[consumerKey{m.Kind, m.ConsumerClient}] && m.ConsumerLoop == ConsumerLoopBookkeeping {
			// OffsetCommit / OffsetFetch of a proven background consumer
			// loop runs on the consumer's timer-driven poll/commit cycle off
			// the HTTP request thread: place it in the worker scope (Optional)
			// so commit-count variance never charges an overlapping test or
			// stalls set end. Data polls stay placed at their answer and
			// required there (in-window owned by that test, outside-window
			// required in Worker).
			e := m.placedAfter(ws, next, selfCallWindows)
			e.Optional = true
			out.Worker = append(out.Worker, e)
			continue
		}
		if len(open) == 0 {
			// A startup self-check to the app's own port starts just before
			// its incoming mirror window ws[next] and finishes after ws[next]
			// ends. Mark ws[next] as a self-call mirror so subsequent boot
			// self-checks are not place-gated behind an incoming mirror test
			// that cannot run until boot finishes.
			if next < len(ws) && m.isSelfCallMirror(ws[next]) {
				selfCallWindows[next] = true
				out.Worker = append(out.Worker, m.placedAfter(ws, next, selfCallWindows))
				continue
			}
			// The gap between two tests. A call sent here and answered at or
			// after the next test's start was in flight when that test began
			// (a consumer's long poll): that test's, as
			// WindowSchedule.InFlightInto has it. Any other is the worker
			// scope's, the app's start included.
			if m.InFlight && next < len(ws) && sched.InFlightInto(m.At, m.Res, ws[next].Start) {
				if opts.routes(m, ws[next]) {
					// Sent before the test began, on its window's clock:
					// not the test's.
					out.Worker = append(out.Worker, m.entry())
					out.Routed = append(out.Routed, RoutedWrite{Mock: m, Test: ws[next].TestCase})
					continue
				}
				out.Tests[next].Mocks = append(out.Tests[next].Mocks, m.entry())
				continue
			}
			// No test's: the worker scope's, from the place it was recorded
			// at.
			out.Worker = append(out.Worker, m.placedAfter(ws, next, selfCallWindows))
			continue
		}
		if ending.Len() == 1 && m.isSelfCallMirror(ws[open[0]]) {
			selfCallWindows[open[0]] = true
			out.Worker = append(out.Worker, m.placedAfter(ws, open[0], selfCallWindows))
			continue
		}
		owner := open[0]
		group := ""
		if ending.Len() > 1 {
			// ending holds exactly the windows that contain the mock's
			// place: its concurrency group, named by them in window order.
			members := append([]int(nil), ending.idx...)
			sort.Ints(members)
			key := groupKey(members)
			if group = groupOf[key]; group == "" {
				group = "g" + strconv.Itoa(len(out.Groups)+1)
				groupOf[key] = group
				g := ConcurrencyGroup{ID: group, Tests: make([]string, 0, len(members))}
				for _, i := range members {
					g.Tests = append(g.Tests, ws[i].TestCase)
				}
				out.Groups = append(out.Groups, g)
			}
			for _, i := range members {
				concurrent[i] = true
			}
		}
		out.Tests[owner].Mocks = append(out.Tests[owner].Mocks, m.entryIn(group))
	}
	for i, c := range concurrent {
		if c {
			out.Concurrent = append(out.Concurrent, ws[i].TestCase)
		}
	}
	return out
}

// consumerKey identifies a message-broker consumer client within a mock kind.
type consumerKey struct {
	kind   Kind
	client string
}

// backgroundConsumerClients identifies consumer clients proven to run an
// asynchronous background consumer loop in this recording because the consumer
// polled strictly outside every recorded test window (before the first test, in
// a quiet gap between tests, or after the last test).
//
// A synchronous consumer that polls solely inside test windows is NOT included,
// so all of its calls stay owned and required by their tests.
func backgroundConsumerClients(ws []TestWindow, ms []WindowedMock, sched *WindowSchedule) map[consumerKey]bool {
	if len(ws) == 0 || len(ms) == 0 {
		return nil
	}
	firstStart := ws[0].Start
	lastEnd := sched.maxEnd[len(ws)-1]

	var out map[consumerKey]bool
	for _, m := range ms {
		if m.ConsumerLoop != ConsumerLoopPoll {
			continue
		}
		beforeAll := m.At.Before(firstStart) && (m.Res.IsZero() || m.Res.Before(firstStart))
		afterAll := m.At.After(lastEnd)
		quietGap := !beforeAll && !afterAll &&
			!sched.Contains(m.At) && !m.Res.IsZero() && !sched.Contains(m.Res) &&
			!windowStartsBetween(ws, m.At, m.Res)
		if beforeAll || afterAll || quietGap {
			if out == nil {
				out = map[consumerKey]bool{}
			}
			out[consumerKey{m.Kind, m.ConsumerClient}] = true
		}
	}
	return out
}

// windowStartsBetween reports whether any window in sorted ws starts strictly
// after from and at or before to.
func windowStartsBetween(ws []TestWindow, from, to time.Time) bool {
	i := sort.Search(len(ws), func(i int) bool { return ws[i].Start.After(from) })
	return i < len(ws) && !ws[i].Start.After(to)
}

// groupKey is a concurrency group's windows, sorted, as one key.
func groupKey(members []int) string {
	var b strings.Builder
	for i, w := range members {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(w))
	}
	return b.String()
}

// windowEnds is a min-heap of window indexes by the window's End.
type windowEnds struct {
	ws  []TestWindow
	idx []int
}

func (h *windowEnds) Len() int           { return len(h.idx) }
func (h *windowEnds) Less(i, j int) bool { return h.ws[h.idx[i]].End.Before(h.ws[h.idx[j]].End) }
func (h *windowEnds) Swap(i, j int)      { h.idx[i], h.idx[j] = h.idx[j], h.idx[i] }
func (h *windowEnds) Push(x any)         { h.idx = append(h.idx, x.(int)) }
func (h *windowEnds) Pop() any {
	n := len(h.idx)
	x := h.idx[n-1]
	h.idx = h.idx[:n-1]
	return x
}

// MarkAtStop marks, of the worker scope, each mock placed at or after from
// (MockEntry.AtStop): the application's shutdown's calls, which a replay
// never waits for before it stops the application. keploy record passes the
// moment it began stopping the application. A mock's place is placed's
// (PlaceOf, as the window mappings read it: its answer's time for a mock
// placed at its answer), else its request time. A zero from marks none.
func MarkAtStop(worker []MockEntry, placed map[string]time.Time, from time.Time) {
	if from.IsZero() {
		return
	}
	for i := range worker {
		at, ok := placed[worker[i].Name]
		if !ok {
			var err error
			if at, err = ParseMockTimestamp(worker[i].ReqTimestampMock); err != nil {
				continue
			}
		}
		if !at.IsZero() && !at.Before(from) {
			worker[i].AtStop = true
		}
	}
}

// LastWindowEnd is when the last of windows ended, read as
// DeriveWindowMappings reads them (a window with no Start is left out; one
// whose End is missing or before its Start ends at its Start): zero for none.
// A worker-scope mock placed after it was recorded after every test's
// answer, by the application on its own or by its shutdown, which a
// recording with no mappings.yaml does not tell apart.
func LastWindowEnd(windows []TestWindow) time.Time {
	var last time.Time
	for _, w := range windows {
		if w.Start.IsZero() {
			continue
		}
		end := w.End
		if end.IsZero() || end.Before(w.Start) {
			end = w.Start
		}
		if end.After(last) {
			last = end
		}
	}
	return last
}
