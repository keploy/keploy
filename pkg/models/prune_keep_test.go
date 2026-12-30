package models

import (
	"errors"
	"testing"
)

func TestEvaluatePruneKeep(t *testing.T) {
	t.Run("fails_closed_on_stats_read_error", func(t *testing.T) {
		dec := EvaluatePruneKeep(PruneKeepInput{
			StatsReadErr: errors.New("agent unreachable"),
		})
		if dec.AllowPrune || dec.RefusalReason == "" {
			t.Fatalf("got %+v, want AllowPrune=false with reason", dec)
		}
	})

	t.Run("fails_closed_on_cold_cache_error", func(t *testing.T) {
		dec := EvaluatePruneKeep(PruneKeepInput{
			MockStats: MockStats{ColdCacheError: "proxy closed"},
		})
		if dec.AllowPrune || dec.RefusalReason == "" {
			t.Fatalf("got %+v, want AllowPrune=false with reason", dec)
		}
	})

	t.Run("fails_closed_when_uncounted_under_exact_serving", func(t *testing.T) {
		dec := EvaluatePruneKeep(PruneKeepInput{
			ExactServing: true,
			MockStats:    MockStats{ColdCacheCounted: false},
		})
		if dec.AllowPrune || dec.RefusalReason == "" {
			t.Fatalf("got %+v, want AllowPrune=false with reason", dec)
		}
	})

	t.Run("allows_uncounted_when_not_exact_serving", func(t *testing.T) {
		dec := EvaluatePruneKeep(PruneKeepInput{
			ExactServing: false,
			MockStats:    MockStats{ColdCacheCounted: false, ColdCacheServed: []string{"cold-1"}},
		})
		if !dec.AllowPrune {
			t.Fatalf("got AllowPrune=false (%q), want true", dec.RefusalReason)
		}
		if _, ok := dec.KeepNames["cold-1"]; !ok {
			t.Fatalf("KeepNames %v dropped cold-1", dec.KeepNames)
		}
	})

	t.Run("keeps_cold_cache_outside_and_passing_own_refused_only", func(t *testing.T) {
		dec := EvaluatePruneKeep(PruneKeepInput{
			ExactServing: true,
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheServed:  []string{"cold-prod-7"},
			},
			OutsideRefused: []UnmatchedCall{
				{ClosestMock: "out-closest", Earlier: "out-earlier"},
			},
			TestCaseResults: []TestResult{
				{
					TestCaseID: "test-pass-refused",
					Status:     TestStatusPassed,
					FailureInfo: FailureInfo{
						UnmatchedCalls: []UnmatchedCall{
							{Protocol: "HTTP", MatchPhase: MatchPhaseBody, ClosestMock: "own-1"},
						},
					},
				},
				{
					TestCaseID: "test-fail-refused",
					Status:     TestStatusFailed,
					FailureInfo: FailureInfo{
						UnmatchedCalls: []UnmatchedCall{
							{Protocol: "HTTP", MatchPhase: MatchPhaseBody, ClosestMock: "fail-own-1"},
						},
					},
				},
				{
					TestCaseID: "test-pass-bg-only",
					Status:     TestStatusPassed,
					FailureInfo: FailureInfo{
						UnmatchedCalls: []UnmatchedCall{
							{Protocol: "HTTP", MatchPhase: MatchPhaseBody, Background: true, ClosestMock: "bg-ignored"},
							{Protocol: "HTTP", MatchPhase: MatchPhaseBody, Answer: AnswerByKind, ClosestMock: "ans-ignored"},
						},
					},
				},
				{
					TestCaseID: "test-pass-not-owned",
					Status:     TestStatusPassed,
					FailureInfo: FailureInfo{
						UnmatchedCalls: []UnmatchedCall{
							{Protocol: "HTTP", MatchPhase: MatchPhaseBody, NotOwned: true, ClosestMock: "not-owned-closest", Earlier: "not-owned-earlier"},
						},
					},
				},
				{
					TestCaseID: "test-pass-own-with-earlier",
					Status:     TestStatusPassed,
					FailureInfo: FailureInfo{
						UnmatchedCalls: []UnmatchedCall{
							{Protocol: "HTTP", MatchPhase: MatchPhaseBody, NotOwned: false, ClosestMock: "own-put-1", Earlier: "early-put"},
						},
					},
				},
				{
					TestCaseID: "test-pass-own-earlier-no-closest",
					Status:     TestStatusPassed,
					FailureInfo: FailureInfo{
						UnmatchedCalls: []UnmatchedCall{
							{Protocol: "HTTP", MatchPhase: MatchPhaseBody, NotOwned: false, Earlier: "early-put-2"},
						},
					},
				},
			},
			TestOwnedMocks: map[string][]string{
				"test-pass-refused":                {"own-1", "own-2"},
				"test-fail-refused":                {"fail-own-1", "fail-own-2"},
				"test-pass-bg-only":                {"bg-test-unused"},
				"test-pass-not-owned":              {"not-owned-test-unused"},
				"test-pass-own-with-earlier":       {"own-put-1", "own-put-2", "own-audit-2"},
				"test-pass-own-earlier-no-closest": {"own-nc-1", "own-nc-2"},
			},
		})
		if !dec.AllowPrune {
			t.Fatalf("got AllowPrune=false (%q), want true", dec.RefusalReason)
		}
		for _, want := range []string{
			"cold-prod-7", "out-closest", "out-earlier",
			"own-1", "own-2",
			"not-owned-closest", "not-owned-earlier",
			"own-put-1", "own-put-2", "own-audit-2", "early-put",
			"own-nc-1", "own-nc-2", "early-put-2",
		} {
			if _, ok := dec.KeepNames[want]; !ok {
				t.Fatalf("KeepNames %v missing %q", dec.KeepNames, want)
			}
		}
		for _, drop := range []string{"fail-own-1", "fail-own-2", "bg-test-unused", "not-owned-test-unused", "bg-ignored", "ans-ignored"} {
			if _, ok := dec.KeepNames[drop]; ok {
				t.Fatalf("KeepNames %v unexpectedly kept %q", dec.KeepNames, drop)
			}
		}
	})

	t.Run("outside_late_refused_keeps_owner_recordings_and_worker_mocks", func(t *testing.T) {
		dec := EvaluatePruneKeep(PruneKeepInput{
			ExactServing: true,
			MockStats:    MockStats{ColdCacheCounted: true},
			LastTestID:   "test-last",
			WorkerMocks:  []string{"worker-gap-1", "worker-gap-2"},
			OutsideRefused: []UnmatchedCall{
				// Empty ClosestMock late call attributed via MadeIn.
				{Protocol: "MySQL", MatchPhase: MatchPhaseBody, Late: true, MadeIn: "test-1"},
				// Empty ClosestMock between-tests call attributed via MadeAfter.
				{Protocol: "HTTP", MatchPhase: MatchPhaseBody, Between: true, MadeAfter: "test-2"},
				// Set-end call with no explicit owner falls back to LastTestID.
				{Protocol: "MySQL", MatchPhase: MatchPhaseBody, Between: true},
				// Background-only outside call must not pull test-3's owned mocks.
				{Protocol: "HTTP", MatchPhase: MatchPhaseBody, Background: true, MadeIn: "test-3"},
			},
			TestOwnedMocks: map[string][]string{
				"test-1":    {"late-own-1a", "late-own-1b"},
				"test-2":    {"late-own-2"},
				"test-3":    {"bg-only-unused"},
				"test-last": {"late-last-own"},
			},
		})
		if !dec.AllowPrune {
			t.Fatalf("got AllowPrune=false (%q), want true", dec.RefusalReason)
		}
		for _, want := range []string{"late-own-1a", "late-own-1b", "late-own-2", "late-last-own", "worker-gap-1", "worker-gap-2"} {
			if _, ok := dec.KeepNames[want]; !ok {
				t.Fatalf("KeepNames %v missing %q", dec.KeepNames, want)
			}
		}
		if _, leaked := dec.KeepNames["bg-only-unused"]; leaked {
			t.Fatalf("KeepNames %v unexpectedly kept bg-only-unused", dec.KeepNames)
		}
	})

	t.Run("outside_late_and_no_closest_keep_same_protocol_unconsumed_and_startup_skips_last_test", func(t *testing.T) {
		dec := EvaluatePruneKeep(PruneKeepInput{
			ExactServing: true,
			MockStats:    MockStats{ColdCacheCounted: true},
			LastTestID:   "test-last",
			OutsideRefused: []UnmatchedCall{
				// Refused late MySQL call whose recording lives inside another test's window.
				{Protocol: "MySQL", MatchPhase: MatchPhaseBody, Between: true, MadeAfter: "test-1"},
				// Refused start-up call (MadeBefore != "") must NOT pull test-last's owned mocks.
				{Protocol: "MySQL", MatchPhase: MatchPhaseBody, MadeBefore: "test-1"},
			},
			TestOwnedMocks: map[string][]string{
				"test-last": {"unrelated-last-http"},
			},
			UnconsumedMocks: []PruneMockRef{
				{Name: "mysql-in-test2-window", Protocol: "MySQL"},
				{Name: "unknown-proto-mock", Protocol: ""},
				{Name: "unused-redis-mock", Protocol: "Redis"},
			},
		})
		if !dec.AllowPrune {
			t.Fatalf("got AllowPrune=false (%q), want true", dec.RefusalReason)
		}
		for _, want := range []string{"mysql-in-test2-window", "unknown-proto-mock"} {
			if _, ok := dec.KeepNames[want]; !ok {
				t.Fatalf("KeepNames %v missing %q", dec.KeepNames, want)
			}
		}
		for _, drop := range []string{"unused-redis-mock", "unrelated-last-http"} {
			if _, ok := dec.KeepNames[drop]; ok {
				t.Fatalf("KeepNames %v unexpectedly kept %q", dec.KeepNames, drop)
			}
		}
	})

	t.Run("counted_refusal_with_wrong_closest_or_failed_test_and_sqs_http_family", func(t *testing.T) {
		// B1: late MySQL call lands inside test-2 (which has a wrong ClosestMock
		// or failed) -> test-1's unconsumed MySQL recording must still be kept.
		// B2: SQS refusal ("SQS") matches HTTP-kind recording ("Http").
		dec := EvaluatePruneKeep(PruneKeepInput{
			ExactServing: true,
			MockStats:    MockStats{ColdCacheCounted: true},
			OutsideRefused: []UnmatchedCall{
				{Protocol: "SQS", MatchPhase: MatchPhaseBody, Between: true, MadeAfter: "test-1"},
			},
			TestCaseResults: []TestResult{
				{
					TestCaseID: "test-2",
					Status:     TestStatusFailed,
					FailureInfo: FailureInfo{
						UnmatchedCalls: []UnmatchedCall{
							{Protocol: "MySQL", MatchPhase: MatchPhaseBody, ClosestMock: "test2-sessions-insert"},
						},
					},
				},
			},
			UnconsumedMocks: []PruneMockRef{
				{Name: "test1-audit-mysql", Protocol: "MySQL"},
				{Name: "test2-sqs-send", Protocol: string(HTTP)},
				{Name: "unrelated-redis", Protocol: string(REDIS)},
			},
		})
		if !dec.AllowPrune {
			t.Fatalf("got AllowPrune=false (%q), want true", dec.RefusalReason)
		}
		for _, want := range []string{"test1-audit-mysql", "test2-sqs-send"} {
			if _, ok := dec.KeepNames[want]; !ok {
				t.Fatalf("KeepNames %v missing %q", dec.KeepNames, want)
			}
		}
		if _, leaked := dec.KeepNames["unrelated-redis"]; leaked {
			t.Fatalf("KeepNames %v unexpectedly kept unrelated-redis", dec.KeepNames)
		}

		// Protocol family table check across all supported parsers.
		pairs := [][2]string{
			{"SQS", "Http"}, {"HTTP", "Http"}, {"HTTP/2", "Http2"},
			{"Postgres", "PostgresV3"}, {"MySQL", "MySQL"}, {"Mongo", "Mongo"},
			{"Redis", "Redis"}, {"gRPC", "gRPC"}, {"Kafka", "Kafka"},
			{"Pulsar", "Pulsar"}, {"Generic", "Generic"},
		}
		for _, pair := range pairs {
			if normalizePruneProtocol(pair[0]) != normalizePruneProtocol(pair[1]) {
				t.Fatalf("protocol mismatch for %q vs %q: %q != %q",
					pair[0], pair[1], normalizePruneProtocol(pair[0]), normalizePruneProtocol(pair[1]))
			}
		}
	})
}
