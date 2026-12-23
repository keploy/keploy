package mock

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestResolveMockStrictOutcome(t *testing.T) {
	tests := []struct {
		name              string
		strict            bool
		strictExplicit    bool
		missesKnown       bool
		missedData        int
		strictRefused     int
		answeredAsAnother int
		wantFail          bool
		wantNotice        bool
		wantKeployErr     bool
	}{
		{
			name:        "unset_no_misses_passes",
			missesKnown: true,
		},
		{
			name:        "unset_unrecorded_call_keeps_runner_rc",
			missesKnown: true,
			missedData:  2,
			wantFail:    false,
		},
		{
			name:          "unset_strict_value_refusal_stays_red",
			missesKnown:   true,
			missedData:    1,
			strictRefused: 1,
			wantFail:      true,
		},
		{
			name:           "explicit_false_unrecorded_call_keeps_runner_rc_no_notice",
			strictExplicit: true,
			missesKnown:    true,
			missedData:     2,
			wantFail:       false,
			wantNotice:     false,
		},
		{
			name:           "explicit_false_strict_value_refusal_keeps_runner_rc_with_notice",
			strictExplicit: true,
			missesKnown:    true,
			missedData:     1,
			strictRefused:  1,
			wantFail:       false,
			wantNotice:     true,
		},
		{
			name:           "explicit_true_unrecorded_call_fails",
			strict:         true,
			strictExplicit: true,
			missesKnown:    true,
			missedData:     1,
			wantFail:       true,
		},
		{
			name:           "explicit_true_strict_value_refusal_fails",
			strict:         true,
			strictExplicit: true,
			missesKnown:    true,
			missedData:     1,
			strictRefused:  1,
			wantFail:       true,
		},
		{
			name:           "explicit_true_unread_misses_fails_with_keploy_err",
			strict:         true,
			strictExplicit: true,
			missesKnown:    false,
			wantFail:       true,
			wantKeployErr:  true,
		},
		{
			name:              "explicit_true_answered_as_another_fails",
			strict:            true,
			strictExplicit:    true,
			missesKnown:       true,
			answeredAsAnother: 1,
			wantFail:          true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveMockStrictOutcome(tc.strict, tc.strictExplicit, tc.missesKnown, tc.missedData, tc.strictRefused, tc.answeredAsAnother)
			if got.fail != tc.wantFail {
				t.Fatalf("fail = %v, want %v (got=%+v)", got.fail, tc.wantFail, got)
			}
			if (got.notice != "") != tc.wantNotice {
				t.Fatalf("notice = %q, wantNotice=%v", got.notice, tc.wantNotice)
			}
			if (got.keployErr != "") != tc.wantKeployErr {
				t.Fatalf("keployErr = %q, wantKeployErr=%v", got.keployErr, tc.wantKeployErr)
			}
		})
	}
}

func TestUnmatchedCallStrictValueRefusal(t *testing.T) {
	cases := []struct {
		name string
		call models.UnmatchedCall
		want bool
	}{
		{name: "no_mocks", call: models.UnmatchedCall{Protocol: "HTTP", MatchPhase: models.MatchPhaseNoMocks}, want: false},
		{name: "schema_other_route", call: models.UnmatchedCall{Protocol: "HTTP", MatchPhase: models.MatchPhaseSchema, ClosestOnAnotherRoute: true}, want: false},
		{name: "strict_value_refusal", call: models.UnmatchedCall{Protocol: "HTTP", MatchPhase: models.MatchPhaseStrict, ClosestMock: "mock-1"}, want: true},
		{name: "body_mismatch_refusal", call: models.UnmatchedCall{Protocol: "Mongo", MatchPhase: models.MatchPhaseBody, ClosestMock: "mock-2"}, want: true},
		{name: "variable_mismatch_refusal", call: models.UnmatchedCall{Protocol: "HTTP", MatchPhase: models.MatchPhaseVariable, ClosestMock: "mock-3"}, want: true},
		{name: "background_never_counts", call: models.UnmatchedCall{Protocol: "HTTP", MatchPhase: models.MatchPhaseStrict, Background: true}, want: false},
		{name: "dns_never_counts", call: models.UnmatchedCall{Protocol: "DNS", MatchPhase: models.MatchPhaseStrict}, want: false},
		{name: "answered_never_counts", call: models.UnmatchedCall{Protocol: "HTTP", MatchPhase: models.MatchPhaseStrict, Answer: "mock-1"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.call.StrictValueRefusal(); got != tc.want {
				t.Fatalf("StrictValueRefusal() = %v, want %v", got, tc.want)
			}
		})
	}
}
