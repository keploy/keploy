package models

import "strings"

// OutsideTestMiss is a call a test set's application made outside every test
// that no mock answered and that fails nothing (TestReport.OutsideTestMisses),
// as the set's report names it: by its shape, as keploy's log lines name a
// call, since a report may be uploaded. Its path by the shape of its segments
// beside its path tag, its host by the shape of its labels beside its host
// tag (the tag the agent's own lines name it by), an IP address whole, and no
// value the call sent.
type OutsideTestMiss struct {
	Protocol string `json:"protocol" yaml:"protocol"`
	// Call is the call's shape: "GET /{}/{}", "A {}.{}.{}." for a DNS
	// lookup.
	Call    string `json:"call" yaml:"call"`
	PathTag string `json:"pathTag,omitempty" yaml:"path_tag,omitempty"`
	// Destination is the host the call was made to, or the name a DNS
	// lookup asked for, by its shape beside its host tag
	// ("{}.{}.{}:443 #3fa2c1d0e9b8"), an IP address whole.
	Destination string `json:"destination,omitempty" yaml:"destination,omitempty"`
	// When is when the application made it: OutsideBeforeFirstTest,
	// OutsideHeld, OutsideBetweenTests, OutsideTrailingTest, or
	// OutsideAfterLastTest.
	When string `json:"when" yaml:"when"`
	// Count is how many times the set's run made it.
	Count int `json:"count" yaml:"count"`
	// NextStep is what to do about it, in keploy's words.
	NextStep string `json:"nextStep" yaml:"next_step"`
	// ClosestMock names the closest recorded mock when the matcher found one.
	ClosestMock string `json:"closestMock,omitempty" yaml:"closest_mock,omitempty" bson:"closestmock,omitempty"`
	// FieldDiffs carries value-free closest-mock field differences (Path and
	// Kind only, with body paths collapsed to "body" so no customer value
	// ever enters the report).
	FieldDiffs []MockFieldDiff `json:"fieldDiffs,omitempty" yaml:"field_diffs,omitempty" bson:"fielddiffs,omitempty"`
}

// When an outside-test miss was made (OutsideTestMiss.When).
const (
	// OutsideBeforeFirstTest: as the application started, before the
	// set's first test (UnmatchedCall.BeforeSet).
	OutsideBeforeFirstTest = "before_first_test"
	// OutsideHeld: held by its parser for a later test's recording, which
	// no test of the set answered (UnmatchedCall.Held).
	OutsideHeld = "held_for_a_later_test"
	// OutsideBetweenTests: made after a test's window closed and before the
	// next test opened (UnmatchedCall.Between): cut-off post-response tail
	// contamination, never blamed on the next test.
	OutsideBetweenTests = "between_tests"
	// OutsideTrailingTest: attributed to an earlier test via TrailsOf or a
	// late decision (UnmatchedCall.Late), never blamed on the test whose read
	// observed it.
	OutsideTrailingTest = "trailing_earlier_test"
	// OutsideAfterLastTest: after the set's last test.
	OutsideAfterLastTest = "after_last_test"
)

// outsideNextDNS and outsideNextCall are an outside-test miss's next step:
// which call it is, the report and the log line name; what to do is one of
// these.
const (
	outsideNextDNS = "the application looked this name up outside every test, and the recording holds no answer for it, so keploy answered it itself: " +
		"if the application should look it up in its tests' runs too, record the test set again so the recording holds the lookup; " +
		"if the name differs from the recording's (a configuration that differs at replay), make the replay's configuration match the recording's; " +
		"to resolve it for real, set test.allowEgress: [dns] (--allow-egress dns)"
	outsideNextCall = "the application made this call outside every test, and no recording answers it, so keploy answered it itself and relayed nothing: " +
		"if the application should make it in its tests' runs too, record the test set again so the recording holds it; " +
		"if it differs from the recording's (a configuration that differs at replay), make the replay's configuration match the recording's; " +
		"to let it reach its real destination, add a bypassRules entry for its host and port"
	outsideNextBetween = "cut-off post-response tail contamination: the application made this call between two tests after the previous test's window closed and before the next test began, so it is not blamed on the next test; " +
		"if this is expected asynchronous background traffic, classify it with a workerMockRule or wait for it before answering the request"
	outsideNextTrailing = "post-response tail attributed to an earlier test: this call arrived after that test's window closed and is not blamed on the following test; " +
		"if this is expected asynchronous background traffic, classify it with a workerMockRule or drain it before the earlier request responds"
)

// outsideTestMissKey is the comparable deduplication key for OutsideTestMissesOf.
type outsideTestMissKey struct {
	protocol    string
	call        string
	pathTag     string
	destination string
	when        string
	nextStep    string
}

func sanitizeOutsideFieldDiffs(diffs []MockFieldDiff) []MockFieldDiff {
	if len(diffs) == 0 {
		return nil
	}
	out := make([]MockFieldDiff, 0, len(diffs))
	for _, d := range diffs {
		path := d.Path
		if strings.HasPrefix(path, "body.") || strings.HasPrefix(path, "body[") {
			path = "body"
		}
		out = append(out, MockFieldDiff{Path: path, Kind: d.Kind})
	}
	return out
}

// OutsideTestMissesOf is calls, the misses a test set's application made
// outside every test that fail nothing, as the set's report names them
// (OutsideTestMiss): each call once, in the order first made, with how many
// times it was made. A connection that sent nothing (MatchPhaseNoRequest)
// asked for nothing and an answered call (Answer) is no miss: both are left
// out. nil for none.
func OutsideTestMissesOf(calls []UnmatchedCall) []OutsideTestMiss {
	var out []OutsideTestMiss
	at := map[outsideTestMissKey]int{}
	for _, c := range calls {
		if c.Answer != "" || c.MatchPhase == MatchPhaseNoRequest {
			continue
		}
		m, key := outsideTestMissOf(c)
		if i, ok := at[key]; ok {
			out[i].Count++
			if out[i].ClosestMock == "" && len(out[i].FieldDiffs) == 0 && (m.ClosestMock != "" || len(m.FieldDiffs) > 0) {
				out[i].ClosestMock = m.ClosestMock
				out[i].FieldDiffs = m.FieldDiffs
			}
			continue
		}
		at[key] = len(out)
		m.Count = 1
		out = append(out, m)
	}
	return out
}

// OutsideTestNextStep is what to do about c, a call the application made
// outside every test that no mock answered and that fails nothing: the
// set's report (OutsideTestMiss.NextStep) and its misses file name it.
func OutsideTestNextStep(c UnmatchedCall) string {
	if strings.EqualFold(c.Protocol, "DNS") {
		return outsideNextDNS
	}
	switch {
	case c.BeforeSet || c.Held:
		return outsideNextCall
	case c.TrailsOf != "" || c.Late:
		return outsideNextTrailing
	case c.Between:
		return outsideNextBetween
	}
	return outsideNextCall
}

// outsideTestMissOf is c as OutsideTestMissesOf names it, with no count.
func outsideTestMissOf(c UnmatchedCall) (OutsideTestMiss, outsideTestMissKey) {
	diffs := sanitizeOutsideFieldDiffs(c.FieldDiffs)
	m := OutsideTestMiss{
		Protocol:    c.Protocol,
		When:        OutsideAfterLastTest,
		NextStep:    OutsideTestNextStep(c),
		ClosestMock: c.ClosestMock,
		FieldDiffs:  diffs,
	}
	switch {
	case c.BeforeSet:
		m.When = OutsideBeforeFirstTest
	case c.Held:
		m.When = OutsideHeld
	case c.TrailsOf != "" || c.Late:
		m.When = OutsideTrailingTest
	case c.Between:
		m.When = OutsideBetweenTests
	}
	if strings.EqualFold(c.Protocol, "DNS") {
		// The proxy's summary is "<qtype> <name>": the name is what the
		// lookup asked for, a value the application chose. A summary of
		// one word is the name, its type the call's command.
		qtype, name, ok := strings.Cut(strings.TrimSpace(c.ActualSummary), " ")
		if !ok {
			qtype, name = c.Command, qtype
		}
		name = strings.TrimSpace(name)
		m.Call = strings.TrimSpace(qtype + " " + HostShape(name))
		m.Destination = TaggedHostLogName(name, c.HostTag)
		return m, outsideTestMissKey{
			protocol:    m.Protocol,
			call:        m.Call,
			pathTag:     m.PathTag,
			destination: m.Destination,
			when:        m.When,
			nextStep:    m.NextStep,
		}
	}
	m.Call = UnmatchedCallLogShape(c)
	m.PathTag = c.PathTag
	m.Destination = TaggedHostLogName(c.Destination, c.HostTag)
	return m, outsideTestMissKey{
		protocol:    m.Protocol,
		call:        m.Call,
		pathTag:     m.PathTag,
		destination: m.Destination,
		when:        m.When,
		nextStep:    m.NextStep,
	}
}
