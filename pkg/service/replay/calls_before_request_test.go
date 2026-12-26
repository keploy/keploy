package replay

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
)

// Each type once, in the order consumed; no DNS lookup and no mock keploy
// reads no type of; at most models.MaxCallsBeforeRequest.
func TestCallsBeforeRequestNamesEachDescribedCallOnce(t *testing.T) {
	lookup := map[string]mockDisplayInfo{
		"poll":  {callType: "Http:GET:/jobs"},
		"token": {callType: "Http:POST:/token"},
		"dns":   {callType: "DNS"},
	}
	consumed := []models.MockState{
		{Name: "poll", Kind: models.HTTP},
		{Name: "dns", Kind: models.DNS},
		{Name: "token", Kind: models.HTTP},
		{Name: "poll", Kind: models.HTTP},
		{Name: "undescribed", Kind: models.HTTP},
	}
	want := []string{"Http:GET:/jobs", "Http:POST:/token"}
	if got := callsBeforeRequest(consumed, lookup); !reflect.DeepEqual(got, want) {
		t.Fatalf("callsBeforeRequest = %q; want %q", got, want)
	}
	if got := callsBeforeRequest(nil, lookup); got != nil {
		t.Fatalf("nothing consumed: %q; want none", got)
	}

	many := make([]models.MockState, 0, models.MaxCallsBeforeRequest+10)
	big := map[string]mockDisplayInfo{}
	for i := 0; i < models.MaxCallsBeforeRequest+10; i++ {
		name := fmt.Sprint("m", i)
		big[name] = mockDisplayInfo{callType: "Http:GET:/" + name}
		many = append(many, models.MockState{Name: name, Kind: models.HTTP})
	}
	if got := callsBeforeRequest(many, big); len(got) != models.MaxCallsBeforeRequest || got[0] != "Http:GET:/m0" {
		t.Fatalf("capped list holds %d, first %q; want %d, the first consumed", len(got), got[0], models.MaxCallsBeforeRequest)
	}
}

// A mock in both lists is listed once, at its first use, with its later
// state and what the agent keeps across uses within a read; onlyFirst names
// what only the first list holds. An empty first list leaves the second as
// it is.
func TestMergeConsumedListsAMockConsumedAgainOnceAsOneReadDoes(t *testing.T) {
	first := []models.MockState{
		{Name: "a", Kind: models.HTTP, Timestamp: 1, LearnedAfterEnd: true, AnsweredIn: []models.WindowAnswer{{Seq: 3, First: 10}}, AnsweredOutsideAt: 5, AnsweredInLost: 1},
		{Name: "b", Kind: models.HTTP, Timestamp: 2},
	}
	then := []models.MockState{
		{Name: "a", Kind: models.HTTP, Timestamp: 7, Usage: models.Updated, EdgeOwned: true, AnsweredIn: []models.WindowAnswer{{Seq: 3, First: 20}, {Seq: 1, First: 21}}, AnsweredInLost: 2},
		{Name: "c", Kind: models.HTTP, Timestamp: 8},
	}
	merged, onlyFirst := mergeConsumed(first, then)
	want := []models.MockState{
		{Name: "a", Kind: models.HTTP, Timestamp: 1, Usage: models.Updated, LearnedAfterEnd: true, EdgeOwned: true,
			AnsweredIn: []models.WindowAnswer{{Seq: 1, First: 21}, {Seq: 3, First: 10}}, AnsweredOutsideAt: 5, AnsweredInLost: 3},
		{Name: "b", Kind: models.HTTP, Timestamp: 2},
		{Name: "c", Kind: models.HTTP, Timestamp: 8},
	}
	if !reflect.DeepEqual(merged, want) {
		t.Fatalf("merged:\n got %+v\nwant %+v", merged, want)
	}
	if !reflect.DeepEqual(onlyFirst, map[string]bool{"b": true}) {
		t.Fatalf("onlyFirst = %v; want only b", onlyFirst)
	}
	if got, only := mergeConsumed(nil, then); !reflect.DeepEqual(got, then) || only != nil {
		t.Fatalf("an empty first list changed the second: %+v, %v", got, only)
	}
}

// gapHooks is an agent whose consumed list drains on every read and lists a
// mock consumed again within a read once, as the real one's does. Each test's
// request consumes its own mocks (own); right after the read that takes a
// test's consumption, the application consumes the mocks after names for it,
// between that test and the next (a poller).
type gapHooks struct {
	prHooks
	own   map[string][]models.MockState
	after map[string][]models.MockState

	mu      sync.Mutex
	pending []models.MockState
	sent    string
}

// consumeLocked lists ms as consumed: one consumed again since the last read
// keeps its place. Caller holds mu.
func (h *gapHooks) consumeLocked(ms []models.MockState) {
	for _, m := range ms {
		if i := slices.IndexFunc(h.pending, func(p models.MockState) bool { return p.Name == m.Name }); i >= 0 {
			h.pending[i] = m
			continue
		}
		h.pending = append(h.pending, m)
	}
}

func (h *gapHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	h.mu.Lock()
	h.consumeLocked(h.own[tc.Name])
	h.sent = tc.Name
	h.mu.Unlock()
	return h.prHooks.SimulateRequest(ctx, tc, testSetID)
}

func (h *gapHooks) GetConsumedMocks(context.Context) ([]models.MockState, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.pending
	h.pending = nil
	if h.sent != "" {
		h.consumeLocked(h.after[h.sent])
		h.sent = ""
	}
	return out, nil
}

// consumedSentInstr notes, for each test case the agent is told to open, the
// mocks the consumed history it was sent names then.
type consumedSentInstr struct {
	*prInstr
	mu   sync.Mutex
	sent map[string][]string
}

func (c *consumedSentInstr) UpdateMockParams(ctx context.Context, params models.MockFilterParams) error {
	if params.OpenTestID != "" {
		names := make([]string, 0, len(params.TotalConsumedMocks))
		for name := range params.TotalConsumedMocks {
			names = append(names, name)
		}
		sort.Strings(names)
		c.mu.Lock()
		c.sent[params.OpenTestID] = names
		c.mu.Unlock()
	}
	return c.prInstr.UpdateMockParams(ctx, params)
}

const (
	pollSummary   = "GET http://poller.example.com/jobs"
	pollType      = "Http:GET:/jobs"
	ordersSummary = "GET http://orders.example.com/v1/orders/7"
	ordersType    = "Http:GET:/v1/orders/{}"
)

// betweenTestsRun replays four tests over mocks that summarise as their URLs
// (mock-0 the app's poller, mock-1..4 one per test). The poller runs after
// each test's consumption is read (after test-2's with a DNS lookup), so each
// run is consumed before the next test's request; test-4's own request calls
// the poller's endpoint too. test-2 and test-4 fail on their answers.
// instrument false runs it as an agent with no application command does.
func betweenTestsRun(t *testing.T, instrument bool) (map[string]models.TestResult, *consumedSentInstr) {
	t.Helper()
	h := newPartialRunHarness(t, 4, 0)
	if !instrument {
		h.replayer.instrument = false
		h.replayer.config.CommandType = string(utils.DockerCompose)
	}
	useYAMLMocks(t, h,
		sessionHTTPMock("http://poller.example.com/jobs"),
		sessionHTTPMock("http://users.example.com/v1/users/1"),
		sessionHTTPMock("http://orders.example.com/v1/orders/7"),
		sessionHTTPMock("http://stock.example.com/v1/items"),
		sessionHTTPMock("http://pay.example.com/v1/charges"))
	poll := models.MockState{Name: "mock-0", Kind: models.HTTP}
	instr := &consumedSentInstr{prInstr: h.instr, sent: map[string][]string{}}
	h.replayer.instrumentation = instr
	h.replayer.hookImpl = &gapHooks{
		prHooks: prHooks{wrongBody: map[string]bool{"test-2": true, "test-4": true}},
		own: map[string][]models.MockState{
			"test-1": {{Name: "mock-1", Kind: models.HTTP}},
			"test-2": {{Name: "mock-2", Kind: models.HTTP, Lifetime: models.LifetimeSession, ReadThrough: true}},
			"test-3": {{Name: "mock-3", Kind: models.HTTP}},
			"test-4": {poll, {Name: "mock-4", Kind: models.HTTP}},
		},
		after: map[string][]models.MockState{
			"test-1": {poll},
			"test-2": {poll, {Name: "dns-0", Kind: models.DNS}},
			"test-3": {poll},
		},
	}
	_ = h.run(t)
	got := map[string]models.TestResult{}
	for _, r := range h.report.results {
		got[r.TestCaseID] = r
	}
	for _, name := range []string{"test-1", "test-2", "test-3", "test-4"} {
		if _, ok := got[name]; !ok {
			t.Fatalf("precondition: %s has no result", name)
		}
	}
	for _, name := range []string{"test-2", "test-4"} {
		if got[name].Status != models.TestStatusFailed {
			t.Fatalf("precondition: %s is %s; want FAILED", name, got[name].Status)
		}
	}
	return got, instr
}

// A call the application made between two test cases (a poller run after
// test-1's consumption was read) is consumed before test-2's request is
// sent: it is named on test-2's row (CallsBeforeRequest), and among test-2's
// matched calls it is marked BeforeRequest, while test-2's own call is not
// and carries its mock's lifetime and read-through. A passing test carries
// the calls made before it too (test-3), DNS left out; a test with none
// before it carries none. A mock consumed before the request and again by it
// (test-4's) is one matched call, not marked: the request made it too. In
// both the instrument path and an agent's with no application command.
// Mutation: read nothing before the request, mark no matched call, or mark
// one the request made too, and a check fails.
func TestRunTestSetTellsCallsMadeBeforeTheRequest(t *testing.T) {
	for _, instrument := range []bool{true, false} {
		t.Run(fmt.Sprint("instrument=", instrument), func(t *testing.T) {
			got, _ := betweenTestsRun(t, instrument)

			if calls := got["test-1"].CallsBeforeRequest; len(calls) != 0 {
				t.Fatalf("test-1: nothing ran before it, but it names %q", calls)
			}
			if calls, want := got["test-2"].CallsBeforeRequest, []string{pollType}; !reflect.DeepEqual(calls, want) {
				t.Fatalf("test-2 (failed): CallsBeforeRequest = %q; want %q", calls, want)
			}
			if calls, want := got["test-3"].CallsBeforeRequest, []string{pollType}; !reflect.DeepEqual(calls, want) {
				t.Fatalf("test-3 (passed): CallsBeforeRequest = %q; want %q", calls, want)
			}

			matched := got["test-2"].FailureInfo.MatchedCalls
			want := []models.MatchedCall{
				{MockName: "mock-0", Protocol: "Http", Summary: pollSummary, CallType: pollType, Lifetime: models.LifetimePerTest, BeforeRequest: true},
				{MockName: "mock-2", Protocol: "Http", Summary: ordersSummary, CallType: ordersType, Lifetime: models.LifetimeSession, ReadThrough: true},
			}
			if !reflect.DeepEqual(matched, want) {
				t.Fatalf("test-2's matched calls:\n got %+v\nwant %+v", matched, want)
			}

			if calls, want := got["test-4"].CallsBeforeRequest, []string{pollType}; !reflect.DeepEqual(calls, want) {
				t.Fatalf("test-4: CallsBeforeRequest = %q; want %q", calls, want)
			}
			matched = got["test-4"].FailureInfo.MatchedCalls
			want = []models.MatchedCall{
				{MockName: "mock-0", Protocol: "Http", Summary: pollSummary, CallType: pollType},
				{MockName: "mock-4", Protocol: "Http", Summary: "GET http://pay.example.com/v1/charges", CallType: "Http:GET:/v1/charges"},
			}
			if !reflect.DeepEqual(matched, want) {
				t.Fatalf("test-4's matched calls:\n got %+v\nwant %+v", matched, want)
			}
		})
	}
}

// Reading what was consumed before the request changes no reader of a test's
// consumption: each test's MockMismatches lists, and the consumed history
// the agent is sent as each test opens names, what they did when the
// poller's call was read with the next test's own (before that read was
// added). Holds with and without it.
func TestRunTestSetBookkeepingIsTheSameWithTheReadBeforeTheRequest(t *testing.T) {
	got, instr := betweenTestsRun(t, true)

	actual := func(name string) []string {
		mm := got[name].MockMismatches
		if mm == nil {
			t.Fatalf("%s has no MockMismatches", name)
		}
		var names []string
		for _, m := range mm.ActualMocks {
			names = append(names, m.Name)
		}
		return names
	}
	for name, want := range map[string][]string{
		"test-1": {"mock-1"},
		"test-2": {"mock-0", "mock-2"},
		"test-3": {"mock-0", "mock-3"},
		"test-4": {"mock-0", "mock-4"},
	} {
		if names := actual(name); !reflect.DeepEqual(names, want) {
			t.Fatalf("%s's MockMismatches.ActualMocks = %v; want %v", name, names, want)
		}
	}

	instr.mu.Lock()
	defer instr.mu.Unlock()
	for name, want := range map[string][]string{
		"test-1": {},
		"test-2": {"mock-1"},
		"test-3": {"mock-0", "mock-1", "mock-2"},
		"test-4": {"dns-0", "mock-0", "mock-1", "mock-2", "mock-3"},
	} {
		sent, ok := instr.sent[name]
		if !ok {
			t.Fatalf("precondition: the agent was never told to open %s", name)
		}
		if !slices.Equal(sent, want) && !(len(sent) == 0 && len(want) == 0) {
			t.Fatalf("as %s opened the agent was sent consumed %v; want %v", name, sent, want)
		}
	}
}

// betweenMissInstr is the harness agent that returns miss, marked as one
// made between two tests (models.UnmatchedCall.Between), at the end read of
// test at, as an agent that closes each test's window as its request returns
// does: the next test's read carries it.
type betweenMissInstr struct {
	*prInstr
	at   string
	miss models.UnmatchedCall
}

func (b *betweenMissInstr) GetMockErrors(ctx context.Context) ([]models.UnmatchedCall, error) {
	if test, ok := models.TestEndRead(ctx); ok && test == b.at {
		_, _ = b.prInstr.GetMockErrors(ctx)
		return []models.UnmatchedCall{b.miss}, nil
	}
	return b.prInstr.GetMockErrors(ctx)
}

// A poller whose ticks between tests always miss is consumed by no read, so
// the read before the request never learns it. Its miss, which the agent
// marks as made between two tests and the next test's read carries, names it
// by its type on that test's row (CallsBeforeRequest), the same type as the
// call it then makes inside the test, served from the test's own recording
// (MatchedCall.CallType): a reader tells that served call is the poller's,
// not the test's. The miss itself goes where it went: the set's, not the
// test's (no UnmatchedCall of it on the test, one outside-test miss in the
// set's report). Mutation: leave the between misses' types off the row, or
// give a served call and a missed one of a query different types, and a
// check fails.
func TestRunTestSetNamesACallMissedBetweenTestsByItsType(t *testing.T) {
	h := newPartialRunHarness(t, 3, 0)
	useYAMLMocks(t, h,
		sessionHTTPMock("http://poller.example.com/v1/jobs/42"),
		sessionHTTPMock("http://users.example.com/v1/users/1"))
	miss := models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /v1/jobs/77", Destination: "poller.example.com",
		Kind: models.MissOutsideTest, Between: true, MatchPhase: models.MatchPhaseSchema}
	h.replayer.instrumentation = &betweenMissInstr{prInstr: h.instr, at: "test-3", miss: miss}
	h.replayer.hookImpl = &gapHooks{
		prHooks: prHooks{wrongBody: map[string]bool{"test-3": true}},
		own: map[string][]models.MockState{
			"test-1": {{Name: "mock-1", Kind: models.HTTP}},
			"test-3": {{Name: "mock-0", Kind: models.HTTP}, {Name: "mock-1", Kind: models.HTTP}},
		},
	}
	_ = h.run(t)

	var test3 *models.TestResult
	for i := range h.report.results {
		if h.report.results[i].TestCaseID == "test-3" {
			test3 = &h.report.results[i]
		}
	}
	if test3 == nil || test3.Status != models.TestStatusFailed {
		t.Fatalf("precondition: test-3 has no FAILED result: %+v", test3)
	}
	const jobsType = "Http:GET:/v1/jobs/{}"
	if got := models.MissCallType(miss); got != jobsType {
		t.Fatalf("precondition: the miss's type is %q; want %q", got, jobsType)
	}
	if calls, want := test3.CallsBeforeRequest, []string{jobsType}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("test-3: CallsBeforeRequest = %q; want the missed poller's type %q", calls, want)
	}
	var served *models.MatchedCall
	for i, m := range test3.FailureInfo.MatchedCalls {
		if m.MockName == "mock-0" {
			served = &test3.FailureInfo.MatchedCalls[i]
		}
	}
	if served == nil {
		t.Fatalf("precondition: test-3's matched calls hold no mock-0: %+v", test3.FailureInfo.MatchedCalls)
	}
	if served.CallType != jobsType || served.BeforeRequest {
		t.Fatalf("test-3's served poller call is %+v; want CallType %q, made in the test (BeforeRequest false)", *served, jobsType)
	}

	// Delivered as before: the set's, not test-3's.
	for _, u := range test3.FailureInfo.UnmatchedCalls {
		if u.ActualSummary == miss.ActualSummary {
			t.Fatalf("the miss made between tests is test-3's: %+v", u)
		}
	}
	if h.report.report == nil || len(h.report.report.OutsideTestMisses) != 1 || h.report.report.OutsideTestMisses[0].When != models.OutsideBetweenTests {
		var got []models.OutsideTestMiss
		if h.report.report != nil {
			got = h.report.report.OutsideTestMisses
		}
		t.Fatalf("the set's report holds outside-test misses %+v; want the one made between tests", got)
	}
}
