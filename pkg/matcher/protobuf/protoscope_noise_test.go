package protobuf

import (
	"slices"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher"
)

// pairsStandOnWhatStaysCompared takes back the paths inside a paired list
// whose pairs would share nothing compared with them excused, refusing the
// list.
func TestPairsStandOnWhatStaysCompared(t *testing.T) {
	exp, act, ok := protoscopeFieldsOfBoth("2: {\n  1: {\"r1\"}\n  2: 1\n}\n2: {\n  1: {\"r2\"}\n  2: 2\n}", "2: {\n  1: {\"r1\"}\n  2: 8\n}\n2: {\n  1: {\"r9\"}\n  2: 2\n}", nil)
	if !ok {
		t.Fatal("bodies not read")
	}
	lists := map[string]string{"2": "2"}
	paths, skipped := pairsStandOnWhatStaysCompared(exp, act, act, nil, nil, lists, nil, []string{"2.1", "2.2", "4"}, nil)
	if !slices.Equal(paths, []string{"4"}) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipOrderAmbiguous}}) {
		t.Fatalf("paths %v skipped %v; want [4], 2 ORDER_AMBIGUOUS", paths, skipped)
	}
	// Pairs that still share a name with the numbers excused: kept.
	exp, act, _ = protoscopeFieldsOfBoth("2: {\n  1: {\"r1\"}\n  2: 1\n}\n2: {\n  1: {\"r2\"}\n  2: 2\n}", "2: {\n  1: {\"r1\"}\n  2: 8\n}\n2: {\n  1: {\"r2\"}\n  2: 9\n}", nil)
	if paths, skipped := pairsStandOnWhatStaysCompared(exp, act, act, nil, nil, lists, nil, []string{"2.2"}, nil); !slices.Equal(paths, []string{"2.2"}) || len(skipped) != 0 {
		t.Fatalf("paths %v skipped %v; want [2.2] kept", paths, skipped)
	}
	// Compared in order, a list that came back reordered only in the
	// values the path excuses (the numbers of two rooms of one name) is no
	// longer reordered with them excused: the path would pass the reorder,
	// so it is taken back, as the JSON learner takes it back. Not reordered,
	// the same path stands.
	rooms := "2: {\n  1: {\"a\"}\n  2: 1\n}\n2: {\n  1: {\"a\"}\n  2: 2\n}\n2: {\n  1: {\"b\"}\n  2: 3\n}"
	swapped := "2: {\n  1: {\"a\"}\n  2: 2\n}\n2: {\n  1: {\"a\"}\n  2: 1\n}\n2: {\n  1: {\"b\"}\n  2: 3\n}"
	exp, paired, _ := protoscopeFieldsOfBoth(rooms, rooms, nil)
	_, live, _ := protoscopeFieldsOfBoth(rooms, swapped, nil)
	if paths, skipped := pairsStandOnWhatStaysCompared(exp, paired, live, nil, nil, lists, lists, []string{"2.2"}, nil); len(paths) != 0 || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipOrderAmbiguous}}) {
		t.Fatalf("a reorder the path excuses: paths %v skipped %v; want none, 2 ORDER_AMBIGUOUS", paths, skipped)
	}
	if paths, skipped := pairsStandOnWhatStaysCompared(exp, paired, live, nil, nil, lists, nil, []string{"2.2"}, nil); !slices.Equal(paths, []string{"2.2"}) || len(skipped) != 0 {
		t.Fatalf("not reordered: paths %v skipped %v; want [2.2] kept", paths, skipped)
	}
}
