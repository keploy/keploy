package mock

import (
	"context"
	"errors"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/protocolbuffers/protoscope"
	"google.golang.org/protobuf/encoding/protowire"

	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	httpMatcher "go.keploy.io/server/v3/pkg/matcher/http"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// CaseOutcome is one recorded request replayed: what the app answered this run, compared with the recording.
type CaseOutcome struct {
	Flow string
	Case *models.TestCase
	// Actual is an HTTP case's answer this run, ActualGrpc a gRPC case's;
	// both nil when the runner did not make the request.
	Actual     *models.HTTPResp
	ActualGrpc *models.GrpcResp
	Passed     bool
	Result     *models.Result
	Skipped    bool
}

// answered reports whether the runner made the case's request this run.
func (o CaseOutcome) answered() bool { return o.Actual != nil || o.ActualGrpc != nil }

// grpcKeys pair a gRPC call with a recorded one, as exactKey and requestKey
// pair an HTTP request: first by its method and every message it sent, then
// by its method alone.
var grpcKeys = []func(models.GrpcReq) string{
	func(r models.GrpcReq) string {
		var b strings.Builder
		b.WriteString(r.Headers.PseudoHeaders[":path"])
		for _, m := range r.AllMessages() {
			b.WriteString("\x00")
			b.WriteString(m.DecodedData)
		}
		return b.String()
	},
	func(r models.GrpcReq) string { return r.Headers.PseudoHeaders[":path"] },
}

// FlowMocks is what one test used and missed this run, next to what its recording lists.
type FlowMocks struct {
	Flow     string
	Expected []models.MockEntry
	Consumed []models.MockState
	Missed   []models.UnmatchedCall
	// Outcome is the verdict of the test's latest run this replay
	// (models.ScopeOutcome*, ScopeOutcomeGated when the replay told it not to
	// run); "" when its harness reported none. Random is how its browser
	// drew its random numbers in that run (models.ScopeWindow.Random).
	Outcome string
	Random  string
}

// CaseReader is an optional MappingDB extension: which cases each flow recorded.
type CaseReader interface {
	GetCases(ctx context.Context, testSetID string) (map[string][]string, error)
}

// replayDetail is everything the outcome needs to say what each test did this run.
type replayDetail struct {
	set     string // the set replayed
	windows []models.ScopeWindow
	starts  []models.ScopeWindow
	// run is when keploy started the test command and when what it started
	// was down: no application it started lived past its end, and none
	// began before the first call keploy saw of it (lifeOf). A series whose
	// rule's timer bound that life did not reach is not due (markEarly).
	// Zero when not measured (a compose run, whose application keploy
	// started apart from the command): every series is due as with no
	// bound.
	run      commandRun
	expected map[string][]models.MockEntry
	recorded map[string][]*models.TestCase
	actual   []*models.TestCase
	// actualShort says why actual is short of the requests the agent
	// captured ("": it is not): a request it lost would read as one the app
	// did not make.
	actualShort string
	// faults is the mocks the agent holds whose answer ends in a fault, by
	// name: the summary names each one served (logFaultsServed).
	faults map[string]*models.Mock
}

// actualCapture keeps the app's incoming requests during a replay, in memory only.
type actualCapture struct {
	done  chan struct{}
	seen  atomic.Int64
	mu    sync.Mutex
	cases []*models.TestCase
}

// watchIncoming starts keeping the app's incoming requests when requests are on; nil when they are off.
func (m *mockService) watchIncoming(ctx context.Context, on bool) *actualCapture {
	if !on {
		return nil
	}
	incoming, err := m.instrumentation.(IncomingReader).GetIncoming(ctx, models.IncomingOptions{
		Filters:            m.config.Record.Filters,
		IgnoreStaticAssets: m.config.Record.IgnoreStaticAssets,
	})
	if err != nil {
		m.logger.Warn("the app's responses will not be compared with the recording: could not read its incoming requests", zap.Error(err))
		return nil
	}
	c := &actualCapture{done: make(chan struct{})}
	go func() {
		defer utils.Recover(m.logger)
		defer close(c.done)
		for tc := range incoming {
			c.seen.Add(1)
			c.mu.Lock()
			c.cases = append(c.cases, tc)
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *actualCapture) list() []*models.TestCase {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*models.TestCase(nil), c.cases...)
}

// requestKey is what makes two requests the same call: the method and the
// path with each segment that names a record blanked (learn.CaseKey, the
// rule the learn step pairs a client test's requests by).
func requestKey(method, rawURL string) string {
	return learn.CaseKey(models.Method(method), rawURL)
}

func exactKey(method, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return strings.ToUpper(method) + " " + rawURL
	}
	return strings.ToUpper(method) + " " + u.Path + "?" + u.Query().Encode()
}

func flowAt[V any](windows []models.ScopeWindow, at time.Time, known map[string]V) (string, bool) {
	best, top := -1, -1
	for i, w := range windows {
		if at.Before(w.Start) || at.After(w.End) {
			continue
		}
		if _, ok := known[w.Name]; ok && (best == -1 || w.Start.After(windows[best].Start)) {
			best = i
		}
		if top == -1 || len(w.Name) < len(windows[top].Name) {
			top = i
		}
	}
	if best == -1 {
		best = top
	}
	if best == -1 {
		return "", false
	}
	return windows[best].Name, true
}

// pairCases matches the requests the runner made this run with the cases each flow recorded, in order within the flow:
// an HTTP request with an HTTP case, compared by compare, a gRPC call with a gRPC case, compared by compareGRPC.
func pairCases(windows []models.ScopeWindow, recorded map[string][]*models.TestCase, actual []*models.TestCase, compare func(*models.TestCase, *models.HTTPResp) (bool, *models.Result), compareGRPC func(*models.TestCase, *models.GrpcResp) (bool, *models.Result)) []CaseOutcome {
	if len(windows) == 0 {
		return nil
	}
	byFlow := make(map[string][]*models.TestCase)
	for _, a := range actual {
		if a.Kind == models.GRPC_EXPORT && compareGRPC == nil {
			continue
		}
		if flow, ok := flowAt(windows, caseTime(a), recorded); ok {
			byFlow[flow] = append(byFlow[flow], a)
		}
	}
	flows := make([]string, 0, len(recorded))
	for flow := range recorded {
		flows = append(flows, flow)
	}
	sort.Strings(flows)
	var out []CaseOutcome
	for _, flow := range flows {
		seen := byFlow[flow]
		sort.SliceStable(seen, func(i, j int) bool { return caseTime(seen[i]).Before(caseTime(seen[j])) })
		used := make([]bool, len(seen))
		cases := recorded[flow]
		outs := make([]CaseOutcome, len(cases))
		for i, rc := range cases {
			outs[i] = CaseOutcome{Flow: flow, Case: rc, Skipped: rc.Kind == models.GRPC_EXPORT && compareGRPC == nil}
		}
		for _, key := range grpcKeys {
			for i, rc := range cases {
				if outs[i].Skipped || outs[i].answered() || rc.Kind != models.GRPC_EXPORT {
					continue
				}
				want := key(rc.GrpcReq)
				for j, a := range seen {
					if used[j] || a.Kind != models.GRPC_EXPORT || key(a.GrpcReq) != want {
						continue
					}
					used[j] = true
					resp := a.GrpcResp
					outs[i].ActualGrpc = &resp
					outs[i].Passed, outs[i].Result = compareGRPC(rc, &resp)
					break
				}
			}
		}
		for _, key := range []func(method, rawURL string) string{exactKey, requestKey} {
			for i, rc := range cases {
				if outs[i].Skipped || outs[i].answered() || rc.Kind == models.GRPC_EXPORT {
					continue
				}
				want := key(string(rc.HTTPReq.Method), rc.HTTPReq.URL)
				for j, a := range seen {
					if used[j] || a.Kind == models.GRPC_EXPORT || key(string(a.HTTPReq.Method), a.HTTPReq.URL) != want {
						continue
					}
					used[j] = true
					resp := a.HTTPResp
					outs[i].Actual = &resp
					outs[i].Passed, outs[i].Result = compare(rc, &resp)
					break
				}
			}
		}
		out = append(out, outs...)
	}
	return out
}

// attributeMocks puts each served mock and each miss under the test that was
// running when it happened. A mock the agent says every test window of is
// put under each test it answered in (answeredInKnown); an older agent's,
// by when it first answered, under one test.
func attributeMocks(windows []models.ScopeWindow, expected map[string][]models.MockEntry, consumed []models.MockState, misses []models.UnmatchedCall) []FlowMocks {
	byFlow := make(map[string]*FlowMocks)
	get := func(flow string) *FlowMocks {
		if f, ok := byFlow[flow]; ok {
			return f
		}
		f := &FlowMocks{Flow: flow}
		byFlow[flow] = f
		return f
	}
	for flow, entries := range expected {
		get(flow).Expected = entries
	}
	bySeq := make(map[uint64]string)
	for _, w := range windows {
		bySeq[w.Seq] = w.Name // no answer names 0: the agent's ids start at 1
	}
	// consumed holds each recording once, with where it answered over every
	// read of the run (consumedReads).
	for _, c := range consumed {
		if answeredInKnown(c) {
			// Under every test whose window was open at one of its serves,
			// once each: two of its windows can be one test's runs.
			var under map[string]bool
			for _, a := range c.AnsweredIn {
				flow, ok := bySeq[a.Seq]
				if !ok || under[flow] {
					continue
				}
				if under == nil {
					under = make(map[string]bool)
				}
				under[flow] = true
				get(flow).Consumed = append(get(flow).Consumed, c)
			}
			continue
		}
		if c.Timestamp == 0 {
			continue // an older agent does not say when it served a mock
		}
		if flow, ok := flowAt(windows, time.Unix(0, c.Timestamp), expected); ok {
			get(flow).Consumed = append(get(flow).Consumed, c)
		}
	}
	for _, miss := range misses {
		if miss.At.IsZero() {
			continue
		}
		if flow, ok := flowAt(windows, miss.At, expected); ok {
			// A test's misses go to the receipt's lines and the replay's
			// hooks, never to the console: none keeps the whole call a
			// charged miss carries for the console alone
			// (models.UnmatchedCall.Whole).
			miss.Whole = nil
			get(flow).Missed = append(get(flow).Missed, miss)
		}
	}
	// The verdict of a test's latest run — "" when that run reported none, not
	// an earlier run's. A test that recorded and used no mocks gets a line
	// only for a verdict (a test the replay gated out has one).
	latest := make(map[string]models.ScopeWindow)
	for _, w := range windows {
		if w.Name == "" {
			continue
		}
		if prev, seen := latest[w.Name]; seen && w.End.Before(prev.End) {
			continue
		}
		latest[w.Name] = w
	}
	for name, w := range latest {
		if f, known := byFlow[name]; known {
			f.Outcome, f.Random = w.Outcome, w.Random
		} else if w.Outcome != "" {
			f := get(name)
			f.Outcome, f.Random = w.Outcome, w.Random
		}
	}
	if len(byFlow) == 0 {
		return nil
	}
	out := make([]FlowMocks, 0, len(byFlow))
	for _, f := range byFlow {
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Flow < out[j].Flow })
	return out
}

// compareGRPCCase checks the app's gRPC answer against the recorded one, as
// compareCase an HTTP one: the case's own noise and the global noise
// forgiven, and the metadata a server mints per call (models.
// IsVolatileResponseHeader).
func (m *mockService) compareGRPCCase(tc *models.TestCase, actual *models.GrpcResp) (bool, *models.Result) {
	tc = m.withRunIDs(tc)
	return grpcMatcher.Match(tc, actual, m.config.Test.GlobalNoise.Global, m.config.Test.IgnoreOrdering, m.logger, false, grpcMatcher.WithAutoHeaderNoise(true))
}

// compareCase checks the app's answer against the recorded one, forgiving the case's own noise and volatile headers.
func (m *mockService) compareCase(tc *models.TestCase, actual *models.HTTPResp) (bool, *models.Result) {
	tc = m.withRunIDs(tc)
	noise := httpMatcher.AddEndpointNoise(m.config.Test.GlobalNoise.Global, m.config.Test.GlobalNoise.Endpoints, tc)
	return httpMatcher.Match(tc, actual, noise, m.config.Test.IgnoreOrdering, m.config.Test.CompareAll, m.logger, false, httpMatcher.WithAutoHeaderNoise(true))
}

// recordedCases loads the cases each flow recorded, keyed by flow, in recorded order.
func (m *mockService) recordedCases(ctx context.Context, name string) map[string][]*models.TestCase {
	reader, ok := m.mappingDB.(CaseReader)
	if !ok || m.testDB == nil {
		return nil
	}
	byFlow, err := reader.GetCases(ctx, name)
	if err != nil {
		m.logger.Debug("could not read which cases each flow recorded", zap.Error(err))
		return nil
	}
	tcs, err := m.testDB.GetTestCases(ctx, name)
	if err != nil {
		var partialLoad *models.PartialTestCasesLoadError
		if !errors.As(err, &partialLoad) || len(tcs) == 0 {
			m.logger.Debug("could not read the recorded cases", zap.Error(err))
			return nil
		}
		m.logger.Warn("some recorded test cases failed to decode; continuing with the remaining valid test cases", zap.String("mock-set", name), zap.Error(err))
	}
	byName := make(map[string]*models.TestCase, len(tcs))
	for _, tc := range tcs {
		byName[tc.Name] = tc
	}
	out := make(map[string][]*models.TestCase, len(byFlow))
	for flow, names := range byFlow {
		for _, n := range names {
			if tc, ok := byName[n]; ok {
				out[flow] = append(out[flow], tc)
			}
		}
	}
	return out
}

// expectedMocks reads which mocks each flow recorded.
func (m *mockService) expectedMocks(ctx context.Context, name string) map[string][]models.MockEntry {
	if m.mappingDB == nil {
		return nil
	}
	byFlow, _, err := m.mappingDB.Get(ctx, name)
	if err != nil {
		m.logger.Debug("could not read which mocks each flow recorded", zap.Error(err))
		return nil
	}
	return byFlow
}

func (m *mockService) withRunIDs(tc *models.TestCase) *models.TestCase {
	if m.ids == nil || m.ids.Empty() || tc == nil {
		return tc
	}
	out := *tc
	out.HTTPResp.Body = m.ids.Rewrite(tc.HTTPResp.Body)
	if len(tc.HTTPResp.Header) > 0 {
		out.HTTPResp.Header = make(map[string]string, len(tc.HTTPResp.Header))
		for k, v := range tc.HTTPResp.Header {
			out.HTTPResp.Header[k] = m.ids.Rewrite(v)
		}
	}
	if tc.Kind == models.GRPC_EXPORT {
		// A gRPC answer holds this run's ids where an HTTP one does: in its
		// messages and its metadata.
		msgs := tc.GrpcResp.AllMessages()
		for i := range msgs {
			msgs[i].DecodedData = rewriteProtoscope(msgs[i].DecodedData, m.ids.Rewrite)
		}
		noMsgs := tc.GrpcResp.NoMessages
		out.GrpcResp.SetMessages(msgs)
		out.GrpcResp.NoMessages = noMsgs
		rewrite := func(h map[string]string) map[string]string {
			if h == nil {
				return nil
			}
			c := make(map[string]string, len(h))
			for k, v := range h {
				c[k] = m.ids.Rewrite(v)
			}
			return c
		}
		out.GrpcResp.Headers.OrdinaryHeaders = rewrite(tc.GrpcResp.Headers.OrdinaryHeaders)
		out.GrpcResp.Trailers.OrdinaryHeaders = rewrite(tc.GrpcResp.Trailers.OrdinaryHeaders)
	}
	return &out
}

// rewriteProtoscope is a protoscope message with rewrite applied to each of
// its strings, read from its bytes: protoscope writes a string quoted, in
// pieces, as hex, or as a message its bytes parse as, so the text alone
// does not show every string. A length-delimited field that is a message is
// rewritten field by field (its lengths stay right); one that is not, or one
// whose id only shows whole, is rewritten as bytes. Text that does not
// encode is rewritten as text.
func rewriteProtoscope(text string, rewrite func(string) string) string {
	wire, err := utils.ProtoTextToWire(text)
	if err != nil {
		return rewrite(text)
	}
	out, changed := rewriteWire(wire, rewrite, 0)
	if !changed {
		return text
	}
	return protoscope.Write(out, protoscope.WriterOptions{})
}

func rewriteWire(b []byte, rewrite func(string) string, depth int) ([]byte, bool) {
	if depth > 64 {
		return b, false
	}
	var out []byte
	changed := false
	for rest := b; len(rest) > 0; {
		num, typ, n := protowire.ConsumeTag(rest)
		if n < 0 {
			return b, false
		}
		m := protowire.ConsumeFieldValue(num, typ, rest[n:])
		if m < 0 {
			return b, false
		}
		field := rest[:n+m]
		rest = rest[n+m:]
		if typ != protowire.BytesType {
			out = append(out, field...)
			continue
		}
		val, _ := protowire.ConsumeBytes(field[n:])
		var nv []byte
		inner := false
		if !printableText(val) {
			// Not text: a nested message, rewritten field by field so its
			// lengths stay right.
			nv, inner = rewriteWire(val, rewrite, depth+1)
		}
		if !inner {
			// Not a message, or one whose fields do not show the id: its
			// bytes as a whole.
			if s := rewrite(string(val)); s != string(val) {
				nv, inner = []byte(s), true
			}
		}
		if !inner {
			out = append(out, field...)
			continue
		}
		changed = true
		out = protowire.AppendTag(out, num, protowire.BytesType)
		out = protowire.AppendBytes(out, nv)
	}
	return out, changed
}

// printableText reports whether b is UTF-8 text of printable characters: a
// string, whatever protoscope's writer made of it (it may read it as a
// message).
func printableText(b []byte) bool {
	if len(b) == 0 || !utf8.Valid(b) {
		return false
	}
	for _, r := range string(b) {
		if !unicode.IsPrint(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}
