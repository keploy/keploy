package replay

import (
	"cmp"
	"slices"

	"go.keploy.io/server/v3/pkg/models"
)

// callsBeforeRequest is what TestResult.CallsBeforeRequest holds of the
// mocks consumed before a test case's request: each one's type, as its
// MatchedCall names it (mockDisplayInfo.callTypeOf, models.MockCallType),
// once, in the order they were consumed, at most
// models.MaxCallsBeforeRequest. A DNS lookup is left out, as it is of
// MatchedCalls, and so is a mock keploy reads no type of. nil for none.
func callsBeforeRequest(consumed []models.MockState, lookup map[string]mockDisplayInfo) []string {
	types := make([]string, 0, len(consumed))
	for _, m := range consumed {
		if m.Kind == models.DNS {
			continue
		}
		types = append(types, lookup[m.Name].callTypeOf())
	}
	return joinCallTypes(nil, types)
}

// betweenCallTypes is the types (models.MissCallType) of the calls among
// read that the application made between two tests and no mock answered
// (models.UnmatchedCall.Between), each once, in the order read: no DNS
// lookup, no connection that sent nothing (MatchPhaseNoRequest), no answered
// call (Answer).
func betweenCallTypes(read []models.UnmatchedCall) []string {
	var types []string
	for _, c := range read {
		if !c.Between || c.Answer != "" || c.MatchPhase == models.MatchPhaseNoRequest {
			continue
		}
		types = append(types, models.MissCallType(c))
	}
	return joinCallTypes(nil, types)
}

// joinCallTypes is a's types, then b's not in a, each once, no empty one, at
// most models.MaxCallsBeforeRequest; nil for none.
func joinCallTypes(a, b []string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, list := range [][]string{a, b} {
		for _, t := range list {
			if t == "" {
				continue
			}
			if _, dup := seen[t]; dup {
				continue
			}
			if len(out) == models.MaxCallsBeforeRequest {
				return out
			}
			seen[t] = struct{}{}
			out = append(out, t)
		}
	}
	return out
}

// mergeConsumed is first, then then, as one read of the agent's consumed list
// holds them when no read is made between them: a mock in both is listed
// once, at its place and first use (Timestamp) in first, with its state in
// then, as MockManager.recordConsumeLocked keeps a mock consumed again before
// the list is read. What that keeps across uses within a read is kept here
// too: a use that learned after the learn step ended (LearnedAfterEnd), one
// served with a header excused (ServedWithHeaderExcusal), one the edge rule
// gave the open test (EdgeOwned, unless a credit replaces it), and where it
// answered (AnsweredIn by window, its first answer outside every window, the
// count it could not keep). onlyFirst names the mocks first holds and then
// does not. With first empty, then is returned as it is.
func mergeConsumed(first, then []models.MockState) (merged []models.MockState, onlyFirst map[string]bool) {
	if len(first) == 0 {
		return then, nil
	}
	merged = make([]models.MockState, 0, len(first)+len(then))
	at := make(map[string]int, len(first)+len(then))
	onlyFirst = make(map[string]bool, len(first))
	for _, m := range first {
		if i, ok := at[m.Name]; ok {
			merged[i] = mergeConsumedState(merged[i], m)
			continue
		}
		at[m.Name] = len(merged)
		merged = append(merged, m)
		onlyFirst[m.Name] = true
	}
	for _, m := range then {
		if i, ok := at[m.Name]; ok {
			merged[i] = mergeConsumedState(merged[i], m)
			delete(onlyFirst, m.Name)
			continue
		}
		at[m.Name] = len(merged)
		merged = append(merged, m)
	}
	return merged, onlyFirst
}

// mergeConsumedState is a mock's later state (later) where its earlier one
// (prev) was listed, as mergeConsumed says.
func mergeConsumedState(prev, later models.MockState) models.MockState {
	later.Timestamp = prev.Timestamp
	later.LearnedAfterEnd = later.LearnedAfterEnd || prev.LearnedAfterEnd
	later.ServedWithHeaderExcusal = later.ServedWithHeaderExcusal || prev.ServedWithHeaderExcusal
	if later.CreditTo == "" && prev.CreditTo == "" {
		later.EdgeOwned = later.EdgeOwned || prev.EdgeOwned
	}
	if len(prev.AnsweredIn) > 0 {
		answered := slices.Clone(prev.AnsweredIn)
		for _, a := range later.AnsweredIn {
			if !slices.ContainsFunc(answered, func(p models.WindowAnswer) bool { return p.Seq == a.Seq }) {
				answered = append(answered, a)
			}
		}
		slices.SortFunc(answered, func(x, y models.WindowAnswer) int { return cmp.Compare(x.Seq, y.Seq) })
		later.AnsweredIn = answered
	}
	if prev.AnsweredOutsideAt != 0 {
		later.AnsweredOutsideAt = prev.AnsweredOutsideAt
	}
	later.AnsweredInLost += prev.AnsweredInLost
	return later
}
