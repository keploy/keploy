package models

import (
	"strings"
	"testing"
)

// The set's report names each outside-test miss by its shape, a host by its
// shape beside its host tag and an IP address whole, once with its count,
// with keploy's next step; an answered call and a connection that sent
// nothing are no miss.
func TestOutsideTestMissesAreNamedByShapeOncePerCall(t *testing.T) {
	calls := []UnmatchedCall{
		{Protocol: "DNS", ActualSummary: "A db.tenant-a.example.", Command: "A", HostTag: "#3fa2c1d0e9b8", BeforeSet: true},
		{Protocol: "HTTP", ActualSummary: "GET /v1/tenants/acme/config", Destination: "config.tenant-a.example:443", HostTag: "#77aa", PathTag: "[path tag #1f2e]", BeforeSet: true},
		{Protocol: "DNS", ActualSummary: "A db.tenant-a.example.", Command: "A", HostTag: "#3fa2c1d0e9b8", BeforeSet: true},
		{Protocol: "HTTP", ActualSummary: "POST /hook", Destination: "10.0.0.7:8080", Held: true},
		{Protocol: "HTTP", ActualSummary: "GET /late", Destination: "10.0.0.7:8080"},
		{Protocol: "HTTP", ActualSummary: "GET /answered", Destination: "10.0.0.7:8080", Answer: "by_kind", BeforeSet: true},
		{Protocol: "Postgres", MatchPhase: MatchPhaseNoRequest, BeforeSet: true},
	}
	got := OutsideTestMissesOf(calls)
	if len(got) != 4 {
		t.Fatalf("got %d misses, want 4 (the DNS lookup once, the config call, the held call, the late call): %+v", len(got), got)
	}
	dns := got[0]
	if dns.Protocol != "DNS" || dns.Call != "A {}.{}.{}." || dns.Destination != "{}.{}.{}. #3fa2c1d0e9b8" || dns.When != OutsideBeforeFirstTest || dns.Count != 2 || dns.NextStep != outsideNextDNS {
		t.Errorf("the DNS lookup reads %+v", dns)
	}
	cfg := got[1]
	if cfg.Call != "GET /{}/{}/{}/{}" || cfg.PathTag != "[path tag #1f2e]" || cfg.Destination != "{}.{}.{}:443 #77aa" || cfg.When != OutsideBeforeFirstTest || cfg.Count != 1 || cfg.NextStep != outsideNextCall {
		t.Errorf("the config call reads %+v", cfg)
	}
	if got[2].When != OutsideHeld || got[2].Destination != "10.0.0.7:8080" {
		t.Errorf("the held call reads %+v; want it held, its IP whole", got[2])
	}
	if got[3].When != OutsideAfterLastTest {
		t.Errorf("the late call reads %+v; want it after the last test", got[3])
	}
	for _, m := range got {
		for _, value := range []string{"tenant-a", "acme", "config.", "db."} {
			if strings.Contains(m.Call+m.Destination, value) {
				t.Errorf("%+v names %q, a value the call sent", m, value)
			}
		}
	}
	if OutsideTestMissesOf(nil) != nil {
		t.Error("no call is no miss")
	}
}

// A DNS summary of one word is the name, its type the call's command.
func TestAnOutsideDNSMissWithAOneWordSummaryIsItsName(t *testing.T) {
	got := OutsideTestMissesOf([]UnmatchedCall{{Protocol: "dns", ActualSummary: "db.example.", Command: "AAAA", BeforeSet: true}})
	if len(got) != 1 || got[0].Call != "AAAA {}.{}." || got[0].Destination != "{}.{}." {
		t.Fatalf("got %+v", got)
	}
}

func TestOutsideTestMissesCarrySanitizedClosestMockAndFieldDiffs(t *testing.T) {
	calls := []UnmatchedCall{
		{
			Protocol:      "HTTP",
			ActualSummary: "GET /v1/bootstrap",
			Destination:   "cfg.internal:8080",
			BeforeSet:     true,
			ClosestMock:   "mock-boot-1",
			FieldDiffs: []MockFieldDiff{
				{Path: "header.X-Apm-Span", Kind: DiffKindMissingInLive, Expected: "secret-span-val"},
				{Path: "body.customer_email", Kind: DiffKindValueChanged, Expected: "alice@example.com", Actual: "bob@example.com"},
			},
		},
		{
			Protocol:      "HTTP",
			ActualSummary: "GET /v1/bootstrap",
			Destination:   "cfg.internal:8080",
			BeforeSet:     true,
			ClosestMock:   "mock-boot-1",
			FieldDiffs: []MockFieldDiff{
				{Path: "header.X-Apm-Span", Kind: DiffKindMissingInLive, Expected: "other-val"},
				{Path: "body.customer_email", Kind: DiffKindValueChanged, Expected: "carol@example.com", Actual: "dave@example.com"},
			},
		},
	}
	got := OutsideTestMissesOf(calls)
	if len(got) != 1 {
		t.Fatalf("got %d misses, want 1 deduplicated boot miss: %+v", len(got), got)
	}
	if got[0].Count != 2 || got[0].ClosestMock != "mock-boot-1" || got[0].When != OutsideBeforeFirstTest {
		t.Fatalf("unexpected boot miss metadata: %+v", got[0])
	}
	if len(got[0].FieldDiffs) != 2 {
		t.Fatalf("FieldDiffs len = %d, want 2: %+v", len(got[0].FieldDiffs), got[0].FieldDiffs)
	}
	if got[0].FieldDiffs[0] != (MockFieldDiff{Path: "header.X-Apm-Span", Kind: DiffKindMissingInLive}) {
		t.Errorf("header diff = %+v, want Path=header.X-Apm-Span Kind=missing_in_live with empty Expected/Actual", got[0].FieldDiffs[0])
	}
	if got[0].FieldDiffs[1] != (MockFieldDiff{Path: "body", Kind: DiffKindValueChanged}) {
		t.Errorf("body diff = %+v, want collapsed Path=body Kind=value_changed with empty Expected/Actual", got[0].FieldDiffs[1])
	}
}

// OutsideTestMissesOf documents "each call once ... with how many times it was
// made". The same call made twice outside every test, whose two misses name
// different closest recordings or diff shapes, must still collapse to one row
// keeping the first non-empty closest mock and sanitized diffs (and backfilling
// when the first miss had none).
func TestOutsideTestMissesSameCallDifferentClosestMockIsOneRow(t *testing.T) {
	calls := []UnmatchedCall{
		{
			Protocol:      "HTTP",
			ActualSummary: "GET /v1/poll",
			Destination:   "cfg.internal:8080",
			BeforeSet:     true,
			ClosestMock:   "mock-3",
			FieldDiffs:    []MockFieldDiff{{Path: "header.X-Span", Kind: DiffKindMissingInLive}},
		},
		{
			Protocol:      "HTTP",
			ActualSummary: "GET /v1/poll",
			Destination:   "cfg.internal:8080",
			BeforeSet:     true,
			ClosestMock:   "mock-7",
			FieldDiffs:    []MockFieldDiff{{Path: "query.page", Kind: DiffKindValueChanged}},
		},
	}
	got := OutsideTestMissesOf(calls)
	if len(got) != 1 || got[0].Count != 2 {
		t.Fatalf("same call made twice outside every test reads as %d rows, want 1 row with count 2: %+v", len(got), got)
	}
	if got[0].ClosestMock != "mock-3" || len(got[0].FieldDiffs) != 1 || got[0].FieldDiffs[0].Path != "header.X-Span" {
		t.Fatalf("deduplicated row should keep first non-empty closest mock/diffs, got %+v", got[0])
	}

	// Backfill case: first miss has empty closest mock/diffs, second populates them.
	backfillCalls := []UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "GET /v1/init", Destination: "cfg.internal:8080", BeforeSet: true},
		{
			Protocol:      "HTTP",
			ActualSummary: "GET /v1/init",
			Destination:   "cfg.internal:8080",
			BeforeSet:     true,
			ClosestMock:   "mock-9",
			FieldDiffs:    []MockFieldDiff{{Path: "header.X-Trace", Kind: DiffKindMissingInLive, Expected: "secret"}},
		},
	}
	bf := OutsideTestMissesOf(backfillCalls)
	if len(bf) != 1 || bf[0].Count != 2 || bf[0].ClosestMock != "mock-9" {
		t.Fatalf("backfill deduplication got %+v", bf)
	}
	if len(bf[0].FieldDiffs) != 1 || bf[0].FieldDiffs[0] != (MockFieldDiff{Path: "header.X-Trace", Kind: DiffKindMissingInLive}) {
		t.Fatalf("backfilled diffs not sanitized: %+v", bf[0].FieldDiffs)
	}
}

// TestOutsideMissRowPairsClosestMockWithItsOwnDiffs verifies that deduplication
// backfills ClosestMock and FieldDiffs together as one pair only when the
// existing row has neither, never pairing one mock with another mock's diffs.
func TestOutsideMissRowPairsClosestMockWithItsOwnDiffs(t *testing.T) {
	calls := []UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "GET /v1/poll", Destination: "cfg.internal:8080", BeforeSet: true, ClosestMock: "mock-3"},
		{
			Protocol:      "HTTP",
			ActualSummary: "GET /v1/poll",
			Destination:   "cfg.internal:8080",
			BeforeSet:     true,
			ClosestMock:   "mock-7",
			FieldDiffs:    []MockFieldDiff{{Path: "query.page", Kind: DiffKindValueChanged}},
		},
	}
	got := OutsideTestMissesOf(calls)
	if len(got) != 1 || got[0].Count != 2 {
		t.Fatalf("got %+v, want 1 row with Count=2", got)
	}
	if got[0].ClosestMock == "mock-3" && len(got[0].FieldDiffs) > 0 {
		t.Fatalf("row paired closest mock-3 with mock-7's diffs: %+v", got[0].FieldDiffs)
	}
}
