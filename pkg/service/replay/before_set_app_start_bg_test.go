package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// TestSetCalls_BeforeSetLaterPauseBackgroundNoticeVsUnknownAndOtherLogin
// verifies the set-level judging contract for app-start misses across both
// modes (M0 unset and M1 KEPLOY_PROVEN=1):
//   - A BeforeSet miss marked Background=true (recorded only in a later pause
//     and hidden solely by IsAppStartHidden) is a notice in OutsideTestMisses,
//     never appears in setCalls.failing(), and fails/quarantines none of the
//     set's 5 tests in either mode.
//   - A BeforeSet miss recorded nowhere (Background=false) or only with
//     another login (Background=false) still fails the set under
//     KEPLOY_PROVEN=1 (Phase 12 exact parity) and is omitted from
//     OutsideTestMisses under M1 so it is reported once in UnclaimedCalls.
func TestSetCalls_BeforeSetLaterPauseBackgroundNoticeVsUnknownAndOtherLogin(t *testing.T) {
	fiveTests := []string{
		"get-ping-1",
		"get-quote-eur-1",
		"get-quote-gbp-1",
		"get-quote-jpy-1",
		"get-quote-chf-1",
	}

	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "M0_unset", proven: ""},
		{name: "M1_proven", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			proven := provenswitch.On()

			// Row 1: Only later-pause background notices at start -> all 5 tests judged,
			// 0 failing, 0 quarantined, notices in OutsideTestMisses with Background=true.
			var sc setCalls
			startNotices := []models.UnmatchedCall{
				{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on ptw_endpoints",
					Destination:   "127.0.0.1:27019",
					Kind:          models.MissOutsideTest,
					BeforeSet:     true,
					Background:    true,
				},
				{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on ptw_endpoints",
					Destination:   "127.0.0.1:27019",
					Kind:          models.MissOutsideTest,
					BeforeSet:     true,
					Background:    true,
				},
			}
			for i, testID := range fiveTests {
				var read []models.UnmatchedCall
				if i == 0 {
					read = startNotices
				}
				rest := sc.takeOf(read, testID)
				if len(rest) != 0 {
					t.Fatalf("test %s charged with start background notice: %+v", testID, rest)
				}
			}
			if fail := sc.failing(); len(fail) != 0 {
				t.Fatalf("failing() = %+v, want 0 failures for later-pause background notices", fail)
			}
			outside := sc.outside(proven)
			if len(outside) != 2 {
				t.Fatalf("outside(%v) = %d items, want 2 notices: %+v", proven, len(outside), outside)
			}
			for _, c := range outside {
				if !c.BeforeSet || !c.Background || c.CountsAgainstTest() {
					t.Fatalf("outside notice mismatch: %+v", c)
				}
			}

			// Row 1b: MongoDB 3-form heartbeat notices at start (claims_fixed, claims_iso,
			// claims_ms: 0 of 3 answered, all 3 Background=true notices) -> set NOT failed
			// (failing()==0, exit 0), all 3 reported in OutsideTestMisses in BOTH modes.
			var scMongo3 setCalls
			mongo3Notices := []models.UnmatchedCall{
				{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on claims_fixed",
					Destination:   "127.0.0.1:27017",
					Kind:          models.MissOutsideTest,
					BeforeSet:     true,
					Background:    true,
				},
				{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on claims_iso",
					Destination:   "127.0.0.1:27017",
					Kind:          models.MissOutsideTest,
					BeforeSet:     true,
					Background:    true,
				},
				{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on claims_ms",
					Destination:   "127.0.0.1:27017",
					Kind:          models.MissOutsideTest,
					BeforeSet:     true,
					Background:    true,
				},
			}
			for i, testID := range fiveTests {
				var read []models.UnmatchedCall
				if i == 0 {
					read = mongo3Notices
				}
				if rest := scMongo3.takeOf(read, testID); len(rest) != 0 {
					t.Fatalf("mongo3 test %s charged with start notice: %+v", testID, rest)
				}
			}
			if fail := scMongo3.failing(); len(fail) != 0 {
				t.Fatalf("mongo3 failing() = %+v, want 0 (set not failed)", fail)
			}
			if out := scMongo3.outside(proven); len(out) != 3 {
				t.Fatalf("mongo3 outside(%v) = %d items, want 3 notices", proven, len(out))
			}

			// Row 2 + Row 3: Start call recorded nowhere OR only with another login
			// (Background=false) MUST still fail the set under KEPLOY_PROVEN=1 while
			// the later-pause background notice stays in OutsideTestMisses.
			for _, badCase := range []struct {
				label   string
				summary string
			}{
				{label: "recorded_nowhere", summary: "find on unknown_collection"},
				{label: "other_login", summary: "findAndModify on ptw_endpoints"},
			} {
				t.Run(badCase.label, func(t *testing.T) {
					var sc2 setCalls
					mixed := []models.UnmatchedCall{
						{
							Protocol:      "MongoDB",
							ActualSummary: "findAndModify on ptw_endpoints",
							Destination:   "127.0.0.1:27019",
							Kind:          models.MissOutsideTest,
							BeforeSet:     true,
							Background:    true,
						},
						{
							Protocol:      "MongoDB",
							ActualSummary: badCase.summary,
							Destination:   "127.0.0.1:27019",
							Kind:          models.MissOutsideTest,
							BeforeSet:     true,
							Background:    false,
						},
					}
					if rest := sc2.takeOf(mixed, fiveTests[0]); len(rest) != 0 {
						t.Fatalf("test 1 charged with BeforeSet calls: %+v", rest)
					}
					fail := sc2.failing()
					out := sc2.outside(proven)
					if proven {
						if len(fail) != 1 || fail[0].ActualSummary != badCase.summary || fail[0].Background {
							t.Fatalf("M1 failing() = %+v, want 1 non-background failure (%s)", fail, badCase.summary)
						}
						if len(out) != 1 || !out[0].Background {
							t.Fatalf("M1 outside(true) = %+v, want only the 1 background notice", out)
						}
					} else {
						if len(fail) != 0 {
							t.Fatalf("M0 failing() = %+v, want 0", fail)
						}
						if len(out) != 2 {
							t.Fatalf("M0 outside(false) = %d, want 2", len(out))
						}
					}
				})
			}
		})
	}
}
