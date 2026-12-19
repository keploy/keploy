# Upgrading to Proven Exact Serving (Sole Default Mode)

Keploy now runs **proven exact serving with post-record learning** as the sole
default mode across all protocols and platforms (Linux, macOS, Windows). The
legacy fuzzy-matching path and the `KEPLOY_PROVEN` switch have been removed.

## What Changed

1. **Exact matching + automatic post-record learning:**
   - `keploy record` automatically runs a post-record learn round to detect
     dynamic fields (timestamps, UUIDs, request IDs, echoed values) and persist
     them onto the recorded mocks.
   - `keploy test` matches outgoing dependency calls strictly against recorded
     mocks (modulo learned/configured noise, clock offsets, and variables).
   - Outgoing mock misses during `keploy test` are reported under
     `unmatched_calls` in the test report; `keploy mock replay --on-miss fail`
     remains strict.
2. **Automatic one-time migration of pre-flip recordings:**
   - Existing pre-flip recordings without a `.proven-migrated` marker are
     automatically migrated on first replay (one-time learn pass writing
     `.proven-migrated` so subsequent runs fail closed on genuine regressions).
3. **No escape hatch (`KEPLOY_PROVEN=0` removed):**
   - `KEPLOY_PROVEN` is no longer read. Legacy fuzzy fallbacks have been
     deleted rather than kept behind a flag.

## Removed CLI Flags and `keploy.yml` Keys

The following CLI flags have been removed outright (passing them returns the
standard unknown-flag error). Setting their corresponding `keploy.yml` keys (or
environment equivalents) logs a `deleted settings are ignored` warning and has
no effect — remove them from your `keploy.yml` and CI scripts:

| Removed Flag | Removed `keploy.yml` Key(s) | Replacement |
| --- | --- | --- |
| `--proven` | `proven`, `test.proven` | Always on; remove the flag/key. |
| `--must-pass` | `test.mustPass`, `mustPass` | Exact serving + learn round; remove the flag/key. |
| `--max-fail-attempts` | `test.maxFailAttempts`, `maxFailAttempts` | Remove the flag/key. |
| `--flaky-check-retry` | `test.maxFlakyChecks`, `maxFlakyChecks` | Remove the flag/key. |
| `--mock-noise-detection` | `test.mockNoiseDetection`, `mockNoiseDetection` | Automatic post-record learn round; remove the flag/key. |
| `--schema-noise-detection` | `test.schemaNoiseDetection`, `schemaNoiseDetection` | Automatic post-record learn round; remove the flag/key. |
| `--health-poll-timeout` | `test.healthPollTimeout`, `healthPollTimeout` | Use `--delay` / `--health-url`; remove the flag/key. |
