package learn

import (
	"strings"
	"testing"
	"time"
)

// TestEarlierOfEarlierTestPreservesRanCallsWhenDemoted verifies that an
// earlier-test ranCalls entry whose Run bit was cleared by a trailing call
// remains classified as ofEarlierTest (and alwaysEarlier / outsideTest), while
// a current-test exchange with an unread payload still fails closed with
// learn.RawOf and a start-up exchange never reports ofEarlierTest.
func TestEarlierOfEarlierTestPreservesRanCallsWhenDemoted(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	demotedRanCall := Earlier{
		Mock:    "mock-t0",
		At:      t0,
		Run:     false,
		StartUp: false,
		Seen: []Seen{{
			Leaf: Leaf{Path: "body.project", Value: "proj-zeta-0001"},
			Live: "proj-omega-9999",
			Side: Request,
		}},
		Payload: Raw{mock: "mock-t0", at: t0, served: true, ordered: true},
	}
	if !demotedRanCall.ofEarlierTest() {
		t.Fatal("demoted ranCalls entry must report ofEarlierTest() == true")
	}
	if !demotedRanCall.alwaysEarlier() {
		t.Fatal("demoted ranCalls entry must report alwaysEarlier() == true")
	}
	if !demotedRanCall.outsideTest() {
		t.Fatal("demoted ranCalls entry must report outsideTest() == true")
	}

	currentUnread := Earlier{
		Mock:    "mock-cur-unread",
		At:      t0,
		Run:     false,
		StartUp: false,
		Seen: []Seen{{
			Leaf: Leaf{Path: "body.other", Value: "val-zeta-0001"},
			Live: "val-omega-9999",
			Side: Request,
		}},
		Payload: Raw{mock: "mock-cur-unread", at: t0, served: true},
	}
	if currentUnread.ofEarlierTest() {
		t.Fatal("current-test exchange with unread payload must report ofEarlierTest() == false")
	}

	currentEmpty := currentUnread
	currentEmpty.Mock = "mock-cur-empty"
	currentEmpty.Payload = Raw{}
	if currentEmpty.ofEarlierTest() {
		t.Fatal("current-test exchange with empty payload must report ofEarlierTest() == false")
	}

	startUpOrdered := Earlier{
		Mock:    "mock-startup",
		At:      t0,
		Run:     true,
		StartUp: true,
		Payload: Raw{mock: "mock-startup", at: t0, served: true, ordered: true},
	}
	if startUpOrdered.ofEarlierTest() {
		t.Fatal("start-up exchange must report ofEarlierTest() == false")
	}

	rec := Shape{Leaves: map[string]Leaf{"header.authorization": {Path: "header.authorization", Value: "Bearer tok-alpha-11111111"}}}
	live := Shape{Leaves: map[string]Leaf{"header.authorization": {Path: "header.authorization", Value: "Bearer tok-beta-22222222"}}}
	callAt := t0.Add(5 * time.Second)

	// Demoted ranCalls must NOT trip payloadless (learn.RawOf).
	if mock, why := payloadless(Input{At: callAt, Earlier: []Earlier{demotedRanCall}}); mock != "" || why != "" {
		t.Fatalf("demoted ranCalls tripped payloadless: mock=%q why=%q", mock, why)
	}
	dsDemoted := Classify(nil, []string{"header.authorization"}, live, rec, callAt, []Earlier{demotedRanCall}, nil, nil)
	if len(dsDemoted) != 1 || dsDemoted[0].Kind != KindNoise {
		t.Fatalf("Classify with demoted ranCalls = %+v; want single KindNoise", dsDemoted)
	}

	// Current-test unread payload MUST still fail closed with learn.RawOf (and
	// zero Payload with learn.Earlier.Payload).
	if mock, why := payloadless(Input{At: callAt, Earlier: []Earlier{currentUnread}}); mock != "mock-cur-unread" || !strings.Contains(why, "learn.RawOf") {
		t.Fatalf("current-test unread payload payloadless = (%q, %q); want mock-cur-unread with learn.RawOf", mock, why)
	}
	if mock, why := payloadless(Input{At: callAt, Earlier: []Earlier{currentEmpty}}); mock != "mock-cur-empty" || !strings.Contains(why, "learn.Earlier.Payload") {
		t.Fatalf("current-test empty payload payloadless = (%q, %q); want mock-cur-empty with learn.Earlier.Payload", mock, why)
	}
	dsUnread := Classify(nil, []string{"header.authorization"}, live, rec, callAt, []Earlier{currentUnread}, nil, nil)
	if len(dsUnread) != 1 || dsUnread[0].Kind != KindUnaccounted || !strings.Contains(dsUnread[0].Why, "learn.RawOf") {
		t.Fatalf("Classify with current-test unread payload = %+v; want KindUnaccounted naming learn.RawOf", dsUnread)
	}
}

// TestPairSpentBackgroundDoesNotBlockUnspentBackground verifies that a spent
// background trailing candidate never blocks a subsequent unspent background
// candidate via spentExact, while a spent own candidate still blocks a
// background candidate ("one call more than the test recorded").
func TestPairSpentBackgroundDoesNotBlockUnspentBackground(t *testing.T) {
	sh := Shape{
		Key:    "GET host /bucket",
		Leaves: map[string]Leaf{"url.query.prefix": {Path: "url.query.prefix", Value: "a"}},
	}
	resBg := Pair(sh, []Candidate{
		{Shape: sh, Background: true, Spent: true},
		{Shape: sh, Background: true, Pairable: true},
	})
	if resBg.Outcome != Exact || resBg.Index != 1 {
		t.Fatalf("spent background blocked unspent background: %+v; want Exact index 1", resBg)
	}
	resOwn := Pair(sh, []Candidate{
		{Shape: sh, Background: false, Spent: true},
		{Shape: sh, Background: true, Pairable: true},
	})
	if resOwn.Outcome != Miss || resOwn.Index != 0 {
		t.Fatalf("spent own candidate failed to block background extra call: %+v; want Miss index 0", resOwn)
	}
}
