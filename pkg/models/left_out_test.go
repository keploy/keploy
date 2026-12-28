package models

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// The bytes a left-out part carries: an embedder that keeps the spans reads
// them, so the names and the time format stay as they are.
func TestLeftOutRequestGolden(t *testing.T) {
	want, err := os.ReadFile("testdata/left_out_request.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 2, 3, 4, 5, 123e6, time.UTC)
	r, ok := NewLeftOutRequest(start.In(time.FixedZone("x", 3600)), start.Add(22*time.Millisecond), LeftOutUnrecordedConnection)
	got, err := json.Marshal(r)
	if err != nil || !ok || string(got) != strings.TrimSpace(string(want)) {
		t.Fatalf("got %s (ok %v, err %v)\nwant %s", got, ok, err, want)
	}
}

func TestLeftOutSpan(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name               string
		start, end         time.Time
		wantStart, wantEnd time.Time
		ok                 bool
	}{
		{"in order", at, at.Add(time.Millisecond), at, at.Add(time.Millisecond), true},
		{"no length", at, at, at.Add(-time.Second), at.Add(time.Second), true},
		{"inverted by 3s", at.Add(3 * time.Second), at, at.Add(-3 * time.Second), at.Add(6 * time.Second), true},
		{"inverted past the bound", at.Add(6 * time.Second), at, time.Time{}, time.Time{}, false},
		{"no request time", time.Time{}, at, time.Time{}, time.Time{}, false},
		{"no response time", at, time.Time{}, time.Time{}, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from, to, ok := LeftOutSpan(tc.start, tc.end)
			if ok != tc.ok || !from.Equal(tc.wantStart) || !to.Equal(tc.wantEnd) {
				t.Fatalf("got [%v, %v] %v, want [%v, %v] %v", from, to, ok, tc.wantStart, tc.wantEnd, tc.ok)
			}
		})
	}
}

func TestHandLeftOutReachesTheContextsReceiver(t *testing.T) {
	at := time.Now()
	r, _ := NewLeftOutRequest(at, at.Add(time.Second), LeftOutLostMock)
	HandLeftOut(context.Background(), r) // no receiver: nothing to do
	var got []LeftOutRequest
	ctx := context.WithoutCancel(WithLeftOutReceiver(context.Background(), func(r LeftOutRequest) { got = append(got, r) }))
	HandLeftOut(ctx, r)
	HandLeftOut(ctx, LeftOutRequest{Reason: LeftOutLostMock}) // no span
	if len(got) != 1 || got[0] != r {
		t.Fatalf("the receiver got %+v, want %+v once", got, r)
	}
}
