package replay

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

// f2dMockKey is the compact identity cached per loaded read-only mock so F2d
// can check whether an unconsumed expected mock has an identical consumed
// counterpart in the same test without retaining full mock bodies in memory.
type f2dMockKey struct {
	kind     models.Kind
	reqKey   string
	ansKey   string
	protocol string
	summary  string
}

type f2dGroupKey struct {
	kind   models.Kind
	reqKey string
	ansKey string
}

// indexReadOnlyIdenticalKeys populates out with compact read-only keys for
// every mock in mocks that satisfies ALL fail-closed F2d preconditions:
//   - models.IsReadOnlyDataMock(m) is true
//   - models.ConcurrentKeysOf(m.Kind) is registered
//   - keys.Shareable(m) is true
//   - keys.Request(m, nil) and keys.Answer(m, nil) both succeed
func indexReadOnlyIdenticalKeys(out map[string]f2dMockKey, mocks []*models.Mock) {
	if out == nil {
		return
	}
	for _, m := range mocks {
		if m == nil || m.Name == "" || m.PayloadOnDisk() {
			continue
		}
		if mk, ok := buildF2dMockKey(m); ok {
			out[m.Name] = mk
		}
	}
}

func buildF2dMockKey(m *models.Mock) (f2dMockKey, bool) {
	if m == nil || m.Name == "" {
		return f2dMockKey{}, false
	}
	if !models.IsReadOnlyDataMock(m) {
		return f2dMockKey{}, false
	}
	keys, ok := models.ConcurrentKeysOf(m.Kind)
	if !ok {
		return f2dMockKey{}, false
	}
	if shareable, _ := keys.Shareable(m); !shareable {
		return f2dMockKey{}, false
	}
	reqKey, ok := keys.Request(m, nil)
	if !ok || reqKey == "" {
		return f2dMockKey{}, false
	}
	ansKey, ok := keys.Answer(m, nil)
	if !ok || ansKey == "" {
		return f2dMockKey{}, false
	}
	proto := string(m.Kind)
	summary := ""
	if keys.Describe != nil {
		p, s := keys.Describe(m)
		if p != "" {
			proto = p
		}
		summary = s
	}
	if summary == "" {
		summary = models.MockSummaryFromSpec(m)
	}
	return f2dMockKey{
		kind:     m.Kind,
		reqKey:   reqKey,
		ansKey:   ansKey,
		protocol: proto,
		summary:  summary,
	}, true
}

// resolveReadOnlyIdenticalKeysOnDemand hydrates only the mocks referenced by a
// mismatching test (expectedNames + consumedNames) whose cached on-disk verdict
// says models.IsReadOnlyDataMock(ref) is true, computes their compact
// f2dMockKey once, and drops the loaded payload immediately.
func resolveReadOnlyIdenticalKeysOnDemand(
	ctx context.Context,
	expectedNames []string,
	consumedNames []string,
	refs map[string]*models.Mock,
	roKeys map[string]f2dMockKey,
	rejected map[string]bool,
) {
	if len(refs) == 0 || roKeys == nil {
		return
	}
	resolveName := func(name string) {
		if name == "" {
			return
		}
		if _, ok := roKeys[name]; ok {
			return
		}
		if rejected != nil && rejected[name] {
			return
		}
		ref := refs[name]
		if ref == nil || !models.IsReadOnlyDataMock(ref) {
			if rejected != nil {
				rejected[name] = true
			}
			return
		}
		full, err := ref.WithPayload(ctx)
		if err != nil || full == nil {
			if rejected != nil {
				rejected[name] = true
			}
			return
		}
		if mk, ok := buildF2dMockKey(full); ok {
			roKeys[name] = mk
		} else if rejected != nil {
			rejected[name] = true
		}
	}
	for _, name := range expectedNames {
		resolveName(name)
	}
	for _, name := range consumedNames {
		resolveName(name)
	}
}

// evaluateFewerIdenticalReads checks whether EVERY unconsumed mock in
// expectedNames (relative to consumedNames) is an identical read-only call
// whose exact (Kind, Request, Answer) key was consumed at least once in this
// same test (1 <= actual < recorded).
//
// Fail-closed guarantees:
//   - 0-of-N reads (none consumed in this test) -> allExcused=false
//   - Any write or non-read-only mock -> allExcused=false
//   - Same request with a different recorded answer -> allExcused=false
//   - Any mock whose Kind has no registered ConcurrentKeys -> allExcused=false
//   - Mixed case (one redundant read + one real missing call) -> allExcused=false
//
// Only when allExcused is true does it return the excused mock-name set and
// deterministic, human-readable notices naming the test case, call, counts,
// and unused mock names.
func evaluateFewerIdenticalReads(
	testCaseID string,
	expectedNames []string,
	consumedNames []string,
	roKeys map[string]f2dMockKey,
	lookup map[string]mockDisplayInfo,
) (excused map[string]bool, allExcused bool, notices []models.FewerIdenticalReadNotice) {
	if len(expectedNames) == 0 || len(consumedNames) == 0 || len(roKeys) == 0 {
		return nil, false, nil
	}

	consumedSet := make(map[string]bool, len(consumedNames))
	consumedGroupCounts := make(map[f2dGroupKey]int)
	for _, name := range consumedNames {
		if consumedSet[name] {
			continue
		}
		consumedSet[name] = true
		if mk, ok := roKeys[name]; ok {
			gk := f2dGroupKey{kind: mk.kind, reqKey: mk.reqKey, ansKey: mk.ansKey}
			consumedGroupCounts[gk]++
		}
	}

	seenExpected := make(map[string]bool, len(expectedNames))
	recordedGroupCounts := make(map[f2dGroupKey]int)
	var missing []string
	for _, name := range expectedNames {
		if seenExpected[name] {
			continue
		}
		seenExpected[name] = true
		if mk, ok := roKeys[name]; ok {
			gk := f2dGroupKey{kind: mk.kind, reqKey: mk.reqKey, ansKey: mk.ansKey}
			recordedGroupCounts[gk]++
		}
		if !consumedSet[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil, false, nil
	}

	excused = make(map[string]bool, len(missing))
	var groupOrder []f2dGroupKey
	unusedByGroup := make(map[f2dGroupKey][]string)
	metaByGroup := make(map[f2dGroupKey]f2dMockKey)
	for _, name := range missing {
		mk, ok := roKeys[name]
		if !ok {
			return nil, false, nil
		}
		gk := f2dGroupKey{kind: mk.kind, reqKey: mk.reqKey, ansKey: mk.ansKey}
		if consumedGroupCounts[gk] < 1 {
			return nil, false, nil
		}
		excused[name] = true
		if _, seen := unusedByGroup[gk]; !seen {
			groupOrder = append(groupOrder, gk)
			metaByGroup[gk] = mk
		}
		unusedByGroup[gk] = append(unusedByGroup[gk], name)
	}

	notices = make([]models.FewerIdenticalReadNotice, 0, len(groupOrder))
	for _, gk := range groupOrder {
		mk := metaByGroup[gk]
		unused := unusedByGroup[gk]
		proto := mk.protocol
		call := mk.summary
		if call == "" && len(unused) > 0 && lookup != nil {
			if info, ok := lookup[unused[0]]; ok {
				if proto == "" {
					proto = info.protocol
				}
				call = info.summaryOf()
			}
		}
		if proto == "" {
			proto = string(mk.kind)
		}
		if call == "" && len(unused) > 0 {
			call = unused[0]
		}
		actual := consumedGroupCounts[gk]
		recorded := recordedGroupCounts[gk]
		if minRecorded := actual + len(unused); recorded < minRecorded {
			recorded = minRecorded
		}
		notices = append(notices, models.FewerIdenticalReadNotice{
			TestCase:      testCaseID,
			Protocol:      proto,
			Call:          call,
			RecordedCount: recorded,
			ActualCount:   actual,
			UnusedMocks:   unused,
		})
	}
	return excused, true, notices
}

// clearExcusedDepAssertion clears missing-dependency rows from dep iff every
// missing mock recorded in dep.Missing is excused by F2d, keeping Checked and
// Consumed intact so a passing F2d test does not emit false MISSING rows.
func clearExcusedDepAssertion(dep depAssertion, excused map[string]bool) depAssertion {
	if len(excused) == 0 || len(dep.Missing) == 0 {
		return dep
	}
	for _, m := range dep.Missing {
		if !excused[m.Name] {
			return dep
		}
	}
	dep.Rows = nil
	dep.LogNames = nil
	dep.Missing = nil
	return dep
}

// withExcusedNames returns a shallow copy of base augmented with excused names
// (used on the streaming path so attachStreamDepResults skips excused reads).
func withExcusedNames(base, excused map[string]bool) map[string]bool {
	if len(excused) == 0 {
		return base
	}
	out := make(map[string]bool, len(base)+len(excused))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range excused {
		if v {
			out[k] = true
		}
	}
	return out
}

// flattenFewerIdenticalReadNotices collects per-test notices in test-result
// order (then sorted for any remaining keys) for TestReport.FewerIdenticalReads.
func flattenFewerIdenticalReadNotices(byTest map[string][]models.FewerIdenticalReadNotice, results []models.TestResult) []models.FewerIdenticalReadNotice {
	if len(byTest) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(byTest))
	var out []models.FewerIdenticalReadNotice
	for _, tr := range results {
		if seen[tr.TestCaseID] {
			continue
		}
		if ns := byTest[tr.TestCaseID]; len(ns) > 0 {
			seen[tr.TestCaseID] = true
			out = append(out, ns...)
		}
	}
	var rest []string
	for tc := range byTest {
		if !seen[tc] && len(byTest[tc]) > 0 {
			rest = append(rest, tc)
		}
	}
	sort.Strings(rest)
	for _, tc := range rest {
		out = append(out, byTest[tc]...)
	}
	return out
}

// formatFewerIdenticalReadWarning renders a concise, self-contained notice
// string suitable for TestReport.CaptureWarnings and console visibility.
func formatFewerIdenticalReadWarning(n models.FewerIdenticalReadNotice) string {
	call := strings.TrimSpace(n.Call)
	if n.Protocol != "" && !strings.HasPrefix(strings.ToUpper(call), strings.ToUpper(n.Protocol)+" ") {
		call = n.Protocol + " " + call
	}
	if len(n.UnusedMocks) > 0 {
		return fmt.Sprintf("fewer identical reads: test %s made %d/%d identical read-only call(s) to %s (unused: %s)",
			n.TestCase, n.ActualCount, n.RecordedCount, call, strings.Join(n.UnusedMocks, ", "))
	}
	return fmt.Sprintf("fewer identical reads: test %s made %d/%d identical read-only call(s) to %s",
		n.TestCase, n.ActualCount, n.RecordedCount, call)
}

func eligibleExpectedNamesOf(expected []models.MockEntry, kinds map[string]models.Kind, excluded map[string]bool) []string {
	eligible := eligibleExpectedEntries(expected, kinds, excluded)
	names := make([]string, 0, len(eligible))
	for _, m := range eligible {
		names = append(names, m.Name)
	}
	return names
}

func consumedAssertedNamesOf(consumed []models.MockState, excluded map[string]bool) []string {
	names := make([]string, 0, len(consumed))
	for _, m := range consumed {
		if excluded[m.Name] || consumedOutsideAssertion(m) {
			continue
		}
		names = append(names, m.Name)
	}
	return names
}
