package learn

import (
	"fmt"
	"testing"
	"time"
)

func TestUnparsedSkipsFutureAwareISO8601TimestampSpan(t *testing.T) {
	recCall := time.Date(2026, 12, 21, 22, 20, 0, 557813000, time.UTC)
	liveCall := recCall.Add(FullRoundLead)
	recExpires := recCall.Add(3 * time.Second).Format("2006-01-02T15:04:05.000000+00:00")
	liveExpires := liveCall.Add(3 * time.Second).Format("2006-01-02T15:04:05.000000+00:00")

	kombu := func(id, rootID, corrID, tag, expires string) string {
		return fmt.Sprintf(
			`{"body": "W1s0LCA0XSwge30sIHsiY2FsbGJhY2tzIjogbnVsbCwgImVycmJhY2tzIjogbnVsbCwgImNoYWluIjogbnVsbCwgImNob3JkIjogbnVsbH1d", "headers": {"id": %q, "root_id": %q, "expires": %q}, "properties": {"correlation_id": %q, "delivery_tag": %q}}`,
			id, rootID, expires, corrID, tag,
		)
	}
	recVal := kombu(
		"1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d",
		"2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d6e",
		"3c4d5e6f-7a8b-4c9d-ae0f-2a3b4c5d6e7f",
		"4d5e6f7a-8b9c-4d0e-bf1a-3b4c5d6e7f8a",
		recExpires,
	)
	liveVal := kombu(
		"a1b2c3d4-e5f6-4a7b-8c9d-f0e1d2c3b4a5",
		"b2c3d4e5-f6a7-4b8c-9d0e-e1d2c3b4a5f6",
		"c3d4e5f6-a7b8-4c9d-ae0f-d2c3b4a5f6e7",
		"d4e5f6a7-b8c9-4d0e-bf1a-c3b4a5f6e7d8",
		liveExpires,
	)

	w := &Window{
		Rec: Span{From: recCall.Add(-50 * time.Millisecond), To: recCall.Add(50 * time.Millisecond)},
		F:   Span{From: liveCall.Add(-50 * time.Millisecond), To: liveCall.Add(50 * time.Millisecond)},
	}

	// 1. unparsed must NOT flag ".557813+00" inside a valid future ISO-8601
	// timestamp at a constant offset from w as an undecodable base64 run.
	if why := unparsed(recVal, liveVal, clockSet{}, w, scriptWhy); why != "" {
		t.Fatalf("unparsed(kombu future expires) = %q, want empty", why)
	}

	// 2. Genuinely undecodable base64 run with '+' outside any timestamp MUST
	// still fail closed, and an aware timestamp whose offset from w differs
	// between runs MUST also fail closed.
	if why := unparsed(`{"k":"abc+def+1"}`, `{"k":"xyz+uvw+2"}`, clockSet{}, w, scriptWhy); why == "" {
		t.Fatal("unparsed accepted genuinely undecodable base64 run; want refusal")
	}
	wMismatch := &Window{
		Rec: Span{From: recCall.Add(-50 * time.Millisecond), To: recCall.Add(50 * time.Millisecond)},
		F:   Span{From: liveCall.Add(-time.Minute - 50*time.Millisecond), To: liveCall.Add(-time.Minute + 50*time.Millisecond)},
	}
	if why := unparsed(recVal, liveVal, clockSet{}, wMismatch, scriptWhy); why == "" {
		t.Fatal("unparsed accepted aware timestamp with mismatched window offset; want refusal")
	}

	// 3. End-to-end ClassifyArrivedSources & ClassifyFollowing on realistic
	// Celery kombu_message bind.$4 payload (matches doccano-postgres).
	const p = "bind.$4"
	recShape := Shape{Leaves: map[string]Leaf{p: {Path: p, Noise: p, Type: String, Value: recVal}}}
	liveShape := Shape{Leaves: map[string]Leaf{p: {Path: p, Noise: p, Type: String, Value: liveVal}}}
	for _, tc := range []struct {
		name string
		got  []Learned
	}{
		{
			name: "ClassifyArrivedSources",
			got:  ClassifyArrivedSources(NewDriftCache(), []string{p}, liveShape, recShape, recCall, liveCall, nil, nil, nil, w, nil, nil, true),
		},
		{
			name: "ClassifyFollowing",
			got:  ClassifyFollowing(NewDriftCache(), []string{p}, liveShape, recShape, recCall, nil, nil, nil, w, nil),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.got) != 1 {
				t.Fatalf("len(learned) = %d, want 1: %+v", len(tc.got), tc.got)
			}
			if tc.got[0].Kind == KindUnaccounted {
				t.Fatalf("kombu_message bind.$4 refused as KindUnaccounted: why=%q", tc.got[0].Why)
			}
		})
	}
}
