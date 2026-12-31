package replay

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// requestsUnread are the test cases of the set RunTestSet is running whose
// opening filter, in record's full round, carried their request
// (models.MockFilterParams.TestRequest) and was answered by an agent that did
// not say its learn step took it (models.TestRequestReadHeader): an agent
// older than the replay. It learned from those tests without their requests,
// so a value the application took from a request (a part of it, a pick from
// it by the clock) may have been learned as noise, an echo or a variable
// whose bind takes any value: none of it is kept (withoutUnreadLearning), and
// a test whose learning is not kept has no verdict, nor has its set
// (markLearningNotKept): it may have passed on that learning alone. RunTestSet
// forgets the previous set's as it begins (reset): test names restart in every
// set. The reasons name the agent by the version it named in its answer to
// the last such filter (agent, pkg.AgentVersionOf; "" where it named none).
type requestsUnread struct {
	mu    sync.Mutex
	tests map[string]bool
	agent string
}

// reset forgets the previous set's.
func (u *requestsUnread) reset() {
	u.mu.Lock()
	u.tests, u.agent = nil, ""
	u.mu.Unlock()
}

// note marks test, whose opening filter the agent that named agent as its
// version answered.
func (u *requestsUnread) note(test, agent string) {
	u.mu.Lock()
	if u.tests == nil {
		u.tests = map[string]bool{}
	}
	u.tests[test] = true
	u.agent = agent
	u.mu.Unlock()
}

// agentVersion is the version the agent named in its answer to the last
// filter noted, "" where it named none.
func (u *requestsUnread) agentVersion() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.agent
}

// set is a copy of the marked tests, nil when none is.
func (u *requestsUnread) set() map[string]bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.tests) == 0 {
		return nil
	}
	out := make(map[string]bool, len(u.tests))
	for t := range u.tests {
		out[t] = true
	}
	return out
}

// absentNotAppliedState tracks whether an opening filter sent non-empty
// AbsentPropagatedHeaders to an agent that did not acknowledge
// X-Keploy-Absent-Propagated-Headers: applied (an older agent).
type absentNotAppliedState struct {
	mu      sync.Mutex
	unacked bool
	agent   string
}

func (s *absentNotAppliedState) reset() {
	s.mu.Lock()
	s.unacked, s.agent = false, ""
	s.mu.Unlock()
}

func (s *absentNotAppliedState) note(agent string) {
	s.mu.Lock()
	s.unacked = true
	if agent != "" {
		s.agent = agent
	}
	s.mu.Unlock()
}

func (s *absentNotAppliedState) reason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.unacked {
		return ""
	}
	if s.agent != "" {
		return "absent propagated-header rules not applied: agent " + s.agent + " predates them"
	}
	return "absent propagated-header rules not applied: agent predates them"
}

// absentHeaderNamesState tracks whether any /updatemockparams ack in the
// current test set lacked X-Keploy-Absent-Header-Names: v1 (older agent).
type absentHeaderNamesState struct {
	mu          sync.Mutex
	unsupported bool
}

func (s *absentHeaderNamesState) reset() {
	s.mu.Lock()
	s.unsupported = false
	s.mu.Unlock()
}

func (s *absentHeaderNamesState) note(supported bool) {
	if supported {
		return
	}
	s.mu.Lock()
	s.unsupported = true
	s.mu.Unlock()
}

func (s *absentHeaderNamesState) isUnsupported() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsupported
}

func hasRequestHeaderBucket(noise map[string]map[string][]string) bool {
	for k, entries := range noise {
		if strings.EqualFold(k, "requestheader") && len(entries) > 0 {
			return true
		}
	}
	return false
}

// shouldDrainExcusedAbsentHeaderNames reports whether this test can have
// recorded absent-header-name excusals on the agent: either the opening filter
// carried non-empty ExcusedAbsentHeaderNames, or a requestheader noise bucket
// is configured globally or for testSetID. When neither is active, skipping
// GET /agent/excusedabsentheaders avoids an extra HTTP round-trip per test on
// the default path.
func (r *Replayer) shouldDrainExcusedAbsentHeaderNames(testSetID string, open testOpening) bool {
	if len(open.excusedAbsentNames) > 0 || open.tolerateAbsentHeaderKeys {
		return true
	}
	if r == nil || r.config == nil {
		return false
	}
	if hasRequestHeaderBucket(r.config.Test.GlobalNoise.Global) {
		return true
	}
	if tsNoise, ok := r.config.Test.GlobalNoise.Testsets[testSetID]; ok && hasRequestHeaderBucket(tsNoise) {
		return true
	}
	return false
}

func (r *Replayer) drainExcusedAbsentHeaderNamesForTest(ctx context.Context, testSetID, testName string, open testOpening) []models.ExcusedAbsentHeader {
	if !r.instrument || r.noAgent || r.absentHeaderNames.isUnsupported() {
		return nil
	}
	if !r.shouldDrainExcusedAbsentHeaderNames(testSetID, open) {
		return nil
	}
	reader, ok := r.instrumentation.(pkg.ExcusedAbsentHeaderNamesReader)
	if !ok {
		return nil
	}
	excused, err := reader.DrainExcusedAbsentHeaderNames(ctx, testName)
	if err != nil || len(excused) == 0 {
		return nil
	}
	return excused
}

// absentExcusedState tracks per-set absent header reasons (from opening and
// test-response providers) and excused test-response headers so
// TestReport.ExcusedAbsentHeaders aggregates both served mocks and excused test
// responses with their Rule and Reason.
type absentExcusedState struct {
	mu          sync.Mutex
	reasons     map[string]AbsentHeaderReason
	respByTest  map[string][]string
	anonCounter int
}

func (s *absentExcusedState) reset() {
	s.mu.Lock()
	s.reasons = nil
	s.respByTest = nil
	s.anonCounter = 0
	s.mu.Unlock()
}

func (s *absentExcusedState) recordReasons(m map[string]AbsentHeaderReason) {
	if len(m) == 0 {
		return
	}
	s.mu.Lock()
	s.recordReasonsLocked(m)
	s.mu.Unlock()
}

func (s *absentExcusedState) recordReasonsLocked(m map[string]AbsentHeaderReason) {
	if len(m) == 0 {
		return
	}
	if s.reasons == nil {
		s.reasons = make(map[string]AbsentHeaderReason, len(m))
	}
	for k, r := range m {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" {
			continue
		}
		prev, exists := s.reasons[lk]
		if !exists {
			s.reasons[lk] = r
			continue
		}
		if prev.Rule == "" && r.Rule != "" {
			prev.Rule = r.Rule
		}
		if prev.Reason == "" && r.Reason != "" {
			prev.Reason = r.Reason
		}
		s.reasons[lk] = prev
	}
}

func (s *absentExcusedState) recordResponseExcused(testName string, excused map[string]struct{}, reasons map[string]AbsentHeaderReason) {
	if len(excused) == 0 && len(reasons) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordReasonsLocked(reasons)
	if len(excused) == 0 {
		return
	}
	keys := make([]string, 0, len(excused))
	for k := range excused {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk != "" {
			keys = append(keys, lk)
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	if s.respByTest == nil {
		s.respByTest = make(map[string][]string)
	}
	slot := testName
	if slot == "" {
		s.anonCounter++
		slot = fmt.Sprintf("#anon-%d", s.anonCounter)
	}
	s.respByTest[slot] = keys
}

func (s *absentExcusedState) clearResponseExcused(testName string) {
	if testName == "" {
		return
	}
	s.mu.Lock()
	delete(s.respByTest, testName)
	s.mu.Unlock()
}

func (s *absentExcusedState) summarize(consumed map[string]models.MockState) []models.ExcusedAbsentHeaderSummary {
	s.mu.Lock()
	var respCopy map[string][]string
	if len(s.respByTest) > 0 {
		respCopy = make(map[string][]string, len(s.respByTest))
		for k, v := range s.respByTest {
			respCopy[k] = append([]string(nil), v...)
		}
	}
	var reasonsCopy map[string]AbsentHeaderReason
	if len(s.reasons) > 0 {
		reasonsCopy = make(map[string]AbsentHeaderReason, len(s.reasons))
		for k, v := range s.reasons {
			reasonsCopy[k] = v
		}
	}
	s.mu.Unlock()
	return summarizeExcusedAbsentHeadersWithDetails(consumed, respCopy, reasonsCopy)
}

// summarizeExcusedAbsentHeaders aggregates ExcusedAbsentHeaders from the set's
// consumed MockStates into a deterministic, name-sorted summary.
func summarizeExcusedAbsentHeaders(consumed map[string]models.MockState) []models.ExcusedAbsentHeaderSummary {
	return summarizeExcusedAbsentHeadersWithDetails(consumed, nil, nil)
}

// summarizeExcusedAbsentHeadersWithDetails aggregates ExcusedAbsentHeaders from
// both served MockStates and excused test responses, attaching Rule and Reason
// from reasons whenever present.
func summarizeExcusedAbsentHeadersWithDetails(
	consumed map[string]models.MockState,
	respByTest map[string][]string,
	reasons map[string]AbsentHeaderReason,
) []models.ExcusedAbsentHeaderSummary {
	if len(consumed) == 0 && len(respByTest) == 0 {
		return nil
	}
	counts := make(map[string]int)
	for _, st := range consumed {
		for _, k := range st.ExcusedAbsentHeaders {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "" {
				continue
			}
			counts[lk]++
		}
	}
	for _, keys := range respByTest {
		for _, k := range keys {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "" {
				continue
			}
			counts[lk]++
		}
	}
	if len(counts) == 0 {
		return nil
	}
	out := make([]models.ExcusedAbsentHeaderSummary, 0, len(counts))
	for name, calls := range counts {
		entry := models.ExcusedAbsentHeaderSummary{Name: name, Calls: calls}
		if r, ok := reasons[name]; ok {
			entry.Rule = r.Rule
			entry.Reason = r.Reason
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// filterExcusedAbsentHeaderNames trims, lowercases, deduplicates, and filters
// provider-supplied absent-header names before sending /updatemockparams,
// dropping empty, malformed (!models.IsValidAbsentHeaderName), policy-refused
// (!models.AllowsAbsentHeaderName), or over-budget names with a warning log
// so one invalid name from a provider never 422-fails the test's filter update.
func (r *Replayer) filterExcusedAbsentHeaderNames(testID string, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	var kept []string
	seen := make(map[string]struct{}, len(names))
	totalBytes := 0
	for _, raw := range names {
		norm := strings.ToLower(strings.TrimSpace(raw))
		if norm == "" || !models.IsValidAbsentHeaderName(norm) || !models.AllowsAbsentHeaderName(norm, nil) {
			if r != nil && r.logger != nil {
				loggedName := norm
				if norm == "" || !models.IsValidAbsentHeaderName(norm) {
					loggedName = "<malformed>"
				}
				r.logger.Warn("dropping invalid, disallowed, or empty excused absent header name before filter update",
					zap.String("testCase", testID),
					zap.String("header", loggedName))
			}
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		if len(kept) >= models.MaxAbsentAgentHeaderCount || totalBytes+len(norm) > models.MaxAbsentTotalBytes {
			if r != nil && r.logger != nil {
				r.logger.Warn("dropping excused absent header name past filter budget before filter update",
					zap.String("testCase", testID),
					zap.String("header", norm))
			}
			continue
		}
		seen[norm] = struct{}{}
		kept = append(kept, norm)
		totalBytes += len(norm)
	}
	return kept
}

// sendFilter sends params to the agent (UpdateMockParams), and, whenever the
// instrumentation implements pkg.FilterAckSender, reads the per-call response
// acknowledgements (TestRequestRead, AbsentPropagatedApplied, and the
// X-Keploy-Absent-Header-Names capability header on every filter ack).
func (r *Replayer) sendFilter(ctx context.Context, params models.MockFilterParams) error {
	if len(params.ExcusedAbsentHeaderNames) > 0 {
		params.ExcusedAbsentHeaderNames = r.filterExcusedAbsentHeaderNames(params.OpenTestID, params.ExcusedAbsentHeaderNames)
	}
	wantReq := params.TestRequest != nil
	if s, ok := r.instrumentation.(pkg.FilterAckSender); ok {
		ack, err := s.SendFilterWithAck(ctx, params)
		if err != nil {
			return err
		}
		r.noteOpening(params, ack.TestRequestRead)
		r.noteAbsentPropagatedAck(params, ack.AbsentPropagatedApplied)
		r.absentHeaderNames.note(ack.AbsentHeaderNames)
		return nil
	}
	var err error
	var reqRead bool
	if wantReq {
		if s, ok := r.instrumentation.(pkg.TestCaseFilterSender); ok {
			reqRead, err = s.SendTestCaseFilter(ctx, params)
		} else {
			err = r.instrumentation.UpdateMockParams(ctx, params)
		}
	} else {
		err = r.instrumentation.UpdateMockParams(ctx, params)
	}
	if err != nil {
		return err
	}
	r.noteOpening(params, reqRead)
	r.noteAbsentPropagatedAck(params, false)
	if len(params.ExcusedAbsentHeaderNames) > 0 || params.TolerateAbsentHeaderKeys {
		r.absentHeaderNames.note(false)
	}
	return nil
}

// noteAbsentPropagatedAck records when non-empty Rule 1 absent agent-header
// rules were sent to an agent that did not acknowledge applying them.
// Per-test ExcusedAbsentHeaderNames are tracked separately via
// absentHeaderNames (TestReport.AbsentHeaderNamesUnsupported).
func (r *Replayer) noteAbsentPropagatedAck(params models.MockFilterParams, applied bool) {
	hasRule1 := len(params.AbsentPropagatedHeaders) > 0 ||
		len(params.AbsentHopMintedHeaders) > 0 ||
		len(params.AbsentMintedAgentKeys) > 0
	if !hasRule1 || applied {
		return
	}
	r.absentNotApplied.note(pkg.AgentVersionOf(r.instrumentation))
}

// noteOpening reads the agent's answer to params, a filter that opened a test
// case and was answered (read: whether the answer said its learn step took
// the request): one that carried the test case's request (record's full
// round) and that the agent did not say its learn step took marks the test
// case (requestsUnread), with the version the agent named in its answer.
func (r *Replayer) noteOpening(params models.MockFilterParams, read bool) {
	if params.TestRequest == nil || read {
		return
	}
	r.requestsUnread.note(params.TestRequest.Test, pkg.AgentVersionOf(r.instrumentation))
}

// withoutUnreadLearning is consumed without what the learn step learned on
// each mock a test whose request the agent did not read consumed (unread,
// consumers: the tests that consumed each mock): its noise (ReqBodyNoise),
// its variables (an echo, a use, a bind) and the variables it bound at an
// earlier mock (Binds), and what it took out, as "<mock> <what> (<kind>)",
// sorted, by every test that consumed a mock it took something off (byTest:
// a test whose request was read that consumed the same mock leaned on it as
// well, served it as the pool's recording a matcher filed a copy of over the
// one the staging put there: from names, by each such test, the tests whose
// requests were not read that consumed its mocks, sorted). A variable is no
// safer than noise there: the place it is bound at
// takes any value its replay sends (a pick from the request bound at its
// first call, and only asserted equal at the next), so nothing an agent
// learned without the request is kept. consumed is not changed: the result
// holds copies of the states it changes.
func withoutUnreadLearning(consumed map[string]models.MockState, consumers map[string][]string, unread map[string]bool) (out map[string]models.MockState, dropped []string, byTest, from map[string][]string) {
	if len(unread) == 0 {
		return consumed, nil, nil, nil
	}
	out = make(map[string]models.MockState, len(consumed))
	for name, st := range consumed {
		took := false
		for _, test := range consumers[name] {
			if unread[test] {
				took = true
				break
			}
		}
		if !took {
			out[name] = st
			continue
		}
		var mock []string
		for field := range st.ReqBodyNoise {
			mock = append(mock, name+" "+field+" (noise)")
		}
		for field, o := range st.Clocks {
			mock = append(mock, name+" "+field+" ("+o.String()+")")
		}
		for v, mv := range st.Variables {
			kind := "variable"
			if mv.Echo {
				kind = "echo"
			}
			mock = append(mock, name+" "+v+" ("+kind+")")
		}
		for at, vars := range st.Binds {
			for v := range vars {
				mock = append(mock, name+" "+v+" (bound at "+at+")")
			}
		}
		if len(mock) > 0 {
			dropped = append(dropped, mock...)
			if byTest == nil {
				byTest = map[string][]string{}
			}
			for _, test := range consumers[name] {
				byTest[test] = append(byTest[test], mock...)
			}
			for _, test := range consumers[name] {
				for _, u := range consumers[name] {
					if !unread[test] && unread[u] {
						if from == nil {
							from = map[string][]string{}
						}
						from[test] = appendOnce(from[test], u)
					}
				}
			}
		}
		st.ReqBodyNoise, st.AutoLearnedNoise, st.Variables, st.Binds, st.Clocks = nil, "", nil, nil, nil
		out[name] = st
	}
	sort.Strings(dropped)
	for test := range byTest {
		sort.Strings(byTest[test])
	}
	for test := range from {
		sort.Strings(from[test])
	}
	return out, dropped, byTest, from
}

// readLearning is consumed, what record's full round learned in testSetID,
// without what the agent learned for a test whose request it did not say it
// read (withoutUnreadLearning), and, by test, what it did not keep of what
// each test consumed (notKept), which it says, naming the tests and the
// fields: each such test has no verdict (learningNotKept). from names, by
// each of those tests whose own request was read, the tests whose requests
// were not read that consumed its mocks (withoutUnreadLearning).
func (r *Replayer) readLearning(testSetID string, consumed map[string]models.MockState, consumers map[string][]string) (kept map[string]models.MockState, notKept, from map[string][]string) {
	consumed, taken := runTakesPlaces(consumed, consumers)
	for _, t := range taken {
		r.logger.Info("keploy follows a test's own variable as the test set's: a later test sends the value it sent",
			zap.String("testSetID", testSetID), zap.String("test", t.Test), zap.String("variable", t.Own), zap.String("setVariable", t.Run), zap.String("mock", t.Mock), zap.String("field", t.Place))
	}
	unread := r.requestsUnread.set()
	if unread == nil {
		return consumed, nil, nil
	}
	kept, dropped, notKept, from := withoutUnreadLearning(consumed, consumers, unread)
	if len(dropped) > 0 {
		r.logger.Error("keploy did not keep what its agent learned on the mocks these tests consumed, and the tests have no verdict: the agent did not say it read their test cases' requests, as an agent older than this keploy does not, so a value the application took from a request may have been learned as noise, or as a variable that takes any value; the recording keeps comparing those fields",
			zap.String("testSetID", testSetID),
			zap.Strings("tests", sortedTests(byName(notKept))),
			zap.Strings("notKept", dropped),
			zap.String("agent", pkg.AgentDidNotSay(r.requestsUnread.agentVersion(), "it read their test cases' requests")),
			zap.String("next_step", learningNotKeptRemedy()))
	}
	return kept, notKept, from
}

// keptLearning is what of consumed readLearning keeps, said nowhere: the
// unresolved shares stripped (exactPlan.stripUnresolved), and what the agent
// learned for a test whose request it did not say it read
// (withoutUnreadLearning). The set's retry cycles are served it
// (serveFirstCycleLearned) before readLearning says what is not kept.
func (r *Replayer) keptLearning(consumed map[string]models.MockState, consumers map[string][]string) map[string]models.MockState {
	kept, _ := runTakesPlaces(r.exact.stripUnresolved(consumed), consumers)
	if unread := r.requestsUnread.set(); unread != nil {
		kept, _, _, _ = withoutUnreadLearning(kept, consumers, unread)
	}
	return kept
}

// runTakesPlaces is consumed with the run's variable in the place of each
// earlier test's own one bound or used where the run's is bound
// (learn.RunTakesPlaces), a mock's state read as learned in the one test
// that consumed it (consumers).
func runTakesPlaces(consumed map[string]models.MockState, consumers map[string][]string) (map[string]models.MockState, []learn.Taken) {
	return learn.RunTakesPlaces(consumed, func(mock string) string {
		if c := consumers[mock]; len(c) == 1 {
			return c[0]
		}
		return ""
	})
}

// learningNotKept is why a test's learning was not kept, naming what, and
// the agent by the version it named (agent; "" where it named none)
// (FailureInfo.LearningNotKept). from are the tests whose requests the agent
// did not say it read that consumed those mocks too, for a test whose own
// request it read (withoutUnreadLearning); none for one whose it did not.
func learningNotKept(fields, from []string, agent string) string {
	if len(from) > 0 {
		return "keploy did not keep what its agent learned on the mocks this test consumed (" + firstNames(fields, 10) + "), which " + strconv.Itoa(len(from)) + " other test case(s) consumed too (" + firstNames(from, 10) + "): " + pkg.AgentDidNotSay(agent, "it read their requests") + ", so a value the application took from one of them may have been learned as noise, or as a variable that takes any value, and this test's run leaned on it; " + learningNotKeptRemedy()
	}
	return "keploy did not keep what its agent learned on the mocks this test consumed (" + firstNames(fields, 10) + "): " + pkg.AgentDidNotSay(agent, "it read the test case's request") + ", so a value the application took from the request may have been learned as noise, or as a variable that takes any value, and this test's run leaned on it; " + learningNotKeptRemedy()
}

// learningNotKeptRemedy is what to do about a test whose learning was not
// kept: run record with an agent that says it read each request, one of this
// keploy's own version.
func learningNotKeptRemedy() string {
	if utils.Version != "" {
		return "run keploy record with the keploy agent of its own version (" + utils.Version + ")"
	}
	return "run keploy record with the keploy agent of its own version"
}

// learningNotKeptReason is why a set is not judged where tests' learning was
// not kept, and they have no verdict for it (tests, sorted; agent as
// learningNotKeptNote's).
func learningNotKeptReason(tests []string, agent string) string {
	return "not judged: " + learningNotKeptNote(tests, agent)
}

// learningNotKeptNote names the tests of a set that have no verdict because
// keploy did not keep their learning (tests, sorted), the agent by the
// version it named (agent; "" where it named none), and what to do.
func learningNotKeptNote(tests []string, agent string) string {
	return "keploy did not keep what its agent learned for " + strconv.Itoa(len(tests)) + " test(s) (" + firstNames(tests, 10) + "), which have no verdict: " + pkg.AgentDidNotSay(agent, "it read their test cases' requests") + "; " + learningNotKeptRemedy()
}

// markLearningNotKept says, on each row of a test notKept names, what of its
// learning was not kept (FailureInfo.LearningNotKept). It returns, sorted,
// the tests a row of which has no verdict for it: a FAILED row keeps its
// verdict, which nothing kept or not kept beside it could have made. from
// and agent are learningNotKept's: by test, the tests whose requests were
// not read that consumed its mocks, and the version the agent named.
func markLearningNotKept(results []models.TestResult, notKept, from map[string][]string, agent string) []string {
	var marked []string
	for i := range results {
		fields, ok := notKept[results[i].TestCaseID]
		if !ok {
			continue
		}
		results[i].FailureInfo.LearningNotKept = learningNotKept(fields, from[results[i].TestCaseID], agent)
		if len(results[i].VerdictUnknown()) > 0 {
			marked = appendOnce(marked, results[i].TestCaseID)
		}
	}
	sort.Strings(marked)
	return marked
}

// noteLearnedAfterEnd records, by test, the mocks of consumed (the test's
// drain) a parser learned on after the set's learn step ended
// (MockState.LearnedAfterEnd): in a retry cycle, or in the streaming pass
// after the set's first run, where keploy keeps nothing learned.
func noteLearnedAfterEnd(late map[string][]string, test string, consumed []models.MockState) {
	for _, m := range consumed {
		if m.LearnedAfterEnd {
			late[test] = appendOnce(late[test], m.Name)
		}
	}
}

// learnedAfterEnd is FailureInfo.LearningNotKept of a test that consumed
// mocks (sorted) a parser learned on after the set's learn step ended.
func learnedAfterEnd(mocks []string) string {
	return "a parser learned on the mocks this test consumed (" + firstNames(mocks, 10) + ") after the test set's learn step ended (in a retry cycle, or in the streaming pass after the set's first run), and keploy keeps nothing learned then: this test's run leaned on that learning, so it has no verdict; " + learnedAfterEndRemedy
}

// learnedAfterEndRemedy is what to do about a test learnedAfterEnd marks.
const learnedAfterEndRemedy = "run keploy record without --retry-passing-test (retryPassing in keploy.yml), and record each streaming test case after the set's other test cases or in a test set of its own, so the test is judged where its learning is kept"

// learnedAfterEndNote names the tests of a set that have no verdict because
// a parser learned on mocks they consumed after the set's learn step ended
// (tests, sorted), and what to do.
func learnedAfterEndNote(tests []string) string {
	return "a parser learned after the test set's learn step ended on mocks " + strconv.Itoa(len(tests)) + " test(s) consumed (" + firstNames(tests, 10) + "), which have no verdict: keploy keeps nothing learned then; " + learnedAfterEndRemedy
}

// markLearnedAfterEnd says, on each row of a test late names, that a parser
// learned on mocks it consumed after the set's learn step ended
// (learnedAfterEnd, in FailureInfo.LearningNotKept, after what is there).
// It returns, sorted, the tests a row of which has no verdict for it: a
// FAILED row keeps its verdict, which no learning could have made.
func markLearnedAfterEnd(results []models.TestResult, late map[string][]string) []string {
	var marked []string
	for i := range results {
		mocks, ok := late[results[i].TestCaseID]
		if !ok || len(mocks) == 0 {
			continue
		}
		sorted := append([]string(nil), mocks...)
		sort.Strings(sorted)
		results[i].FailureInfo.LearningNotKept = joinNotes(results[i].FailureInfo.LearningNotKept, learnedAfterEnd(sorted))
		if len(results[i].VerdictUnknown()) > 0 {
			marked = appendOnce(marked, results[i].TestCaseID)
		}
	}
	sort.Strings(marked)
	return marked
}

// joinNotes is a, and b after it, "; " between: each a note of tests a set
// with a verdict of its own does not judge (runShape.staleWhy).
func joinNotes(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// byName is the set of m's keys.
func byName(m map[string][]string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// strictMockWindowEnvMode delegates to config.StrictMockWindowEnvMode so
// process env and test t.Setenv overrides apply consistently:
//
//	+1 = explicitly enabled ("1", "true", "yes", "on") -- overrides keploy.yml false
//	-1 = explicitly disabled ("0", "false", "no", "off") -- opts out to legacy path
//	 0 = unset or unrecognized -- fall back to explicit config opt-out
func strictMockWindowEnvMode() int {
	return config.StrictMockWindowEnvMode()
}

// strictMockWindowOptedOut reports whether the user explicitly opted out of
// exact matching via KEPLOY_STRICT_MOCK_WINDOW=0 or an explicit
// test.strictMockWindow: false in keploy.yml. A zero-valued config.Config{}
// built in Go code never opts out.
// KEPLOY_STRICT_MOCK_WINDOW wins over config in both directions.
func (r *Replayer) strictMockWindowOptedOut() bool {
	if r == nil {
		return config.StrictMockWindowOptedOut(nil)
	}
	return config.StrictMockWindowOptedOut(r.config)
}

// exactMatchingForSet returns the single per-test-set exact-matching decision.
// Before resolveExactServingForSet runs (e.g. direct unit tests), it falls back
// to provenswitch.ExactMatching() unless strictMockWindow was explicitly opted
// out. Once resolved at RunTestSet start, every replay exact-matching decision
// reads this value so an older agent (legacy agent) or explicit strictMockWindow
// opt-out runs the entire set on the released legacy path.
func (r *Replayer) exactMatchingForSet() bool {
	if r == nil {
		return provenswitch.ExactMatching()
	}
	r.exactForSetMu.Lock()
	state := r.exactForSetState
	r.exactForSetMu.Unlock()
	switch state {
	case 1:
		return true
	case -1:
		return false
	default:
		if r.strictMockWindowOptedOut() {
			return false
		}
		return provenswitch.ExactMatching()
	}
}

// exactProbeMaxAttempts and exactProbeRetryDelay control brief retries when
// probing GET /agent/health for X-Keploy-Exact-Serving fails with a transport
// error, timeout, or non-200 status. Only an HTTP 200 answer without the header
// is treated as an older agent; persistent probe errors stop the set as not
// judged rather than silently turning strict matching off on a new agent.
var (
	exactProbeMaxAttempts = 3
	exactProbeRetryDelay  = 150 * time.Millisecond
)

// exactLegacyNotice is the plain-language notice emitted once per run when the
// connected agent predates strict matching (answered HTTP 200 on /agent/health
// without X-Keploy-Exact-Serving).
const exactLegacyNotice = "The keploy agent is older than this keploy, so calls were matched as in the earlier release. Update the agent to get strict matching."

// strictMockWindowOptOutNotice is emitted once per run when the user
// explicitly opted out via strictMockWindow: false in keploy.yml.
const strictMockWindowOptOutNotice = "strictMockWindow is off in your keploy.yml, so Keploy matches this set as before. Remove the line to get exact matching."

// strictMockWindowEnvOptOutNotice is emitted once per run when the user
// explicitly opted out via KEPLOY_STRICT_MOCK_WINDOW=0 without setting
// strictMockWindow: false in keploy.yml.
const strictMockWindowEnvOptOutNotice = "KEPLOY_STRICT_MOCK_WINDOW=0 is set, so Keploy matches this set as before. Unset it to get exact matching."

// strictMockWindowBothOptOutNotice is emitted once per run when both
// strictMockWindow: false in keploy.yml and KEPLOY_STRICT_MOCK_WINDOW=0 are set.
const strictMockWindowBothOptOutNotice = "strictMockWindow is off in your keploy.yml and KEPLOY_STRICT_MOCK_WINDOW=0 is set, so Keploy matches this set as before. Remove the line and unset the variable to get exact matching."

// exactOptedOutForSet reports whether the current test set is on the legacy
// path due to an explicit strictMockWindow opt-out (as opposed to an older
// agent omitting X-Keploy-Exact-Serving on /agent/health).
func (r *Replayer) exactOptedOutForSet() bool {
	if r == nil {
		return false
	}
	r.exactForSetMu.Lock()
	optedOut := r.exactForSetOptedOut
	r.exactForSetMu.Unlock()
	return optedOut
}

// resetExactRunNotice clears the once-per-run legacy and opt-out notice
// latches at the start of Replayer.Start so each replay run emits each notice
// at most once.
func (r *Replayer) resetExactRunNotice() {
	if r == nil {
		return
	}
	r.exactForSetMu.Lock()
	r.exactLegacyNoticed = false
	r.strictWindowOptOutNoticed = false
	r.exactForSetMu.Unlock()
}

// resetExactForSet clears the per-test-set exact-matching decision at the
// entry of RunTestSet so no state from a previous set can linger before
// resolveExactServingForSet runs for the new set. The per-run notice latch
// (exactLegacyNoticed) is intentionally preserved across sets in the same run.
func (r *Replayer) resetExactForSet() {
	if r == nil {
		return
	}
	r.exactForSetMu.Lock()
	r.exactForSetState = 0
	r.exactForSetOptedOut = false
	r.exactForSetLegacyWarning = ""
	r.exactForSetMu.Unlock()
}

// exactLegacyWarning returns the test-report warning recorded when this test
// set emitted the once-per-run older-agent notice (empty on subsequent sets in
// the same run or on strict sets).
func (r *Replayer) exactLegacyWarning() string {
	if r == nil {
		return ""
	}
	r.exactForSetMu.Lock()
	w := r.exactForSetLegacyWarning
	r.exactForSetMu.Unlock()
	return w
}

// probeExactServingWithRetry calls prober.SupportsExactServing up to
// exactProbeMaxAttempts times with exactProbeRetryDelay between retries.
func (r *Replayer) probeExactServingWithRetry(ctx context.Context, prober pkg.ExactServingProber) (bool, int, error) {
	attempts := exactProbeMaxAttempts
	if attempts < 1 {
		attempts = 1
	}
	var supported bool
	var probeErr error
	used := 0
	for attempt := 1; attempt <= attempts; attempt++ {
		used = attempt
		supported, probeErr = prober.SupportsExactServing(ctx)
		if probeErr == nil {
			return supported, used, nil
		}
		if attempt == attempts || ctx.Err() != nil {
			break
		}
		if exactProbeRetryDelay > 0 {
			timer := time.NewTimer(exactProbeRetryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, used, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return false, used, probeErr
}

// resolveExactServingForSet decides once at the start of a test set whether
// this set runs exact matching or the released legacy path.
//
//   - Only an HTTP 200 /agent/health answer WITHOUT X-Keploy-Exact-Serving is
//     treated as an older agent (exactForSetState = -1); a plain-language
//     notice is logged at WARN and recorded into TestReport.CaptureWarnings
//     once per run.
//   - A transport error, timeout, or non-200 status is retried briefly and
//     then returned as an error so the caller stops the run rather than
//     silently turning strict matching off on a new agent.
//   - When instrumentation does not implement pkg.ExactServingProber and no
//     health header is available, exact serving is assumed with an INFO log.
func (r *Replayer) resolveExactServingForSet(ctx context.Context, testSetID string, healthHdr http.Header) error {
	if r == nil {
		return nil
	}
	if !provenswitch.ExactMatching() || r.noAgent {
		r.exactForSetMu.Lock()
		r.exactForSetState = -1
		r.exactForSetOptedOut = false
		r.exactForSetLegacyWarning = ""
		r.exactForSetMu.Unlock()
		return nil
	}
	if r.strictMockWindowOptedOut() {
		envOff := strictMockWindowEnvMode() == -1
		ymlOff := r.config != nil && r.config.Test.StrictMockWindowExplicitOff
		notice := strictMockWindowOptOutNotice
		switch {
		case envOff && ymlOff:
			notice = strictMockWindowBothOptOutNotice
		case envOff:
			notice = strictMockWindowEnvOptOutNotice
		}
		r.exactForSetMu.Lock()
		r.exactForSetState = -1
		r.exactForSetOptedOut = true
		emitNotice := !r.strictWindowOptOutNoticed
		if emitNotice {
			r.strictWindowOptOutNoticed = true
			r.exactForSetLegacyWarning = notice
		} else {
			r.exactForSetLegacyWarning = ""
		}
		r.exactForSetMu.Unlock()
		if emitNotice && r.logger != nil {
			r.logger.Warn(notice, zap.String("test_set", testSetID))
		}
		return nil
	}
	if healthHdr == nil {
		if sr, ok := r.instrumentation.(pkg.StartupHealthReader); ok {
			healthHdr = sr.TakeStartupHealth()
		}
	}
	var supported bool
	var probeErr error
	var agentVer string
	if healthHdr != nil {
		supported = models.IsExactServingAck(healthHdr.Get(models.ExactServingAckHeader))
		agentVer = strings.TrimSpace(healthHdr.Get(models.AgentVersionHeader))
	} else {
		prober, ok := r.instrumentation.(pkg.ExactServingProber)
		if !ok {
			r.exactForSetMu.Lock()
			r.exactForSetState = 1
			r.exactForSetOptedOut = false
			r.exactForSetLegacyWarning = ""
			r.exactForSetMu.Unlock()
			if r.logger != nil {
				r.logger.Info("instrumentation does not expose exact-serving health probe; assuming exact serving for this test set",
					zap.String("test_set", testSetID))
			}
			return nil
		}
		var attempts int
		supported, attempts, probeErr = r.probeExactServingWithRetry(ctx, prober)
		if probeErr == nil {
			agentVer = strings.TrimSpace(pkg.AgentVersionOf(r.instrumentation))
		}
		if probeErr != nil {
			agentURI := ""
			if r.config != nil {
				agentURI = pkg.ShownAgentURI(r.config.AgentURI())
			}
			if r.logger != nil {
				r.logger.Error("agent exact-serving health probe failed; stopping the run instead of falling back to legacy matching",
					zap.String("test_set", testSetID),
					zap.String("agent_uri", agentURI),
					zap.Int("attempts", attempts),
					zap.Error(probeErr))
			}
			return fmt.Errorf("agent exact-serving health probe failed for test set %q after %d attempts; stopping the run: %w", testSetID, attempts, probeErr)
		}
	}
	if supported {
		r.exactForSetMu.Lock()
		r.exactForSetState = 1
		r.exactForSetOptedOut = false
		r.exactForSetLegacyWarning = ""
		r.exactForSetMu.Unlock()
		return nil
	}
	r.exactForSetMu.Lock()
	r.exactForSetState = -1
	r.exactForSetOptedOut = false
	emitNotice := !r.exactLegacyNoticed
	if emitNotice {
		r.exactLegacyNoticed = true
		r.exactForSetLegacyWarning = exactLegacyNotice
	} else {
		r.exactForSetLegacyWarning = ""
	}
	r.exactForSetMu.Unlock()
	if emitNotice && r.logger != nil {
		agentURI := ""
		if r.config != nil {
			agentURI = pkg.ShownAgentURI(r.config.AgentURI())
		}
		fields := []zap.Field{
			zap.String("test_set", testSetID),
			zap.String("agent_uri", agentURI),
		}
		if agentVer != "" {
			fields = append(fields, zap.String("agent_version", agentVer))
		}
		r.logger.Warn(exactLegacyNotice, fields...)
	}
	return nil
}

// sortedTests are set's tests, sorted.
func sortedTests(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
