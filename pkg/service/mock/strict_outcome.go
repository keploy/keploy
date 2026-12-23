package mock

// mockStrictOutcome is the single decision returned by resolveMockStrictOutcome
// for `keploy mock replay`'s --strict exit-code gate:
//   - explicit --strict=true / mock.strict: true -> fails (FailedByStrict) on
//     an unread miss list, any counted miss, or any call answered as another;
//   - unset (default false) -> calls without any recorded counterpart print
//     and keep the user command's exit code as in v3.13.23, while calls that
//     strict matching refused because a recorded call differed in a real value
//     (strictRefused > 0) stay red with their reason;
//   - explicit --strict=false / mock.strict: false -> keeps the user command's
//     exit code even when strictRefused > 0, emitting one clear notice (the
//     refused calls themselves stay refused).
type mockStrictOutcome struct {
	fail      bool
	keployErr string
	logMsg    string
	nextStep  string
	notice    string
}

func resolveMockStrictOutcome(strict, strictExplicit, missesKnown bool, missedData, strictRefused, answeredAsAnother int) mockStrictOutcome {
	if strict {
		if !missesKnown {
			return mockStrictOutcome{
				fail:      true,
				keployErr: "--strict could not verify this replay: the agent could not report every call no recorded mock answered",
				logMsg:    "replay failed under --strict: the agent could not report every call no recorded mock answered, so a clean run could not be proven",
				nextStep:  "drop --strict to accept an unverified run, or remove the cause named in why and replay again",
			}
		}
		if missedData > 0 {
			return mockStrictOutcome{
				fail:     true,
				logMsg:   "replay failed under --strict: recorded dependency calls were missed",
				nextStep: "a dependency contract drifted; re-record the set (keploy mock record) or add the new calls with --on-miss record",
			}
		}
		if answeredAsAnother > 0 {
			return mockStrictOutcome{
				fail:     true,
				logMsg:   "replay failed under --strict: calls were answered with the recording of another call, not their own",
				nextStep: "re-record the set so each call has its own recording",
			}
		}
		return mockStrictOutcome{}
	}

	if strictRefused > 0 {
		if strictExplicit {
			return mockStrictOutcome{
				notice: "strict matching refused recorded call(s) that differed in a real value, but explicit --strict=false keeps the test command's exit code; the call(s) themselves remained refused",
			}
		}
		return mockStrictOutcome{
			fail:     true,
			logMsg:   "replay failed: strict matching refused recorded call(s) that differed in a real value",
			nextStep: "inspect the refused call diff above, update the recording (keploy mock record), or pass --strict=false to keep the test command's exit code",
		}
	}

	return mockStrictOutcome{}
}
