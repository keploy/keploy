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
   - Pre-2025 HTTP/1.1 recordings that omitted the `Host` header (path-only
     URLs with no recorded destination) automatically backfill `Host` from
     the live outgoing destination during that migration pass with a one-line
     notice naming the test set; every replay after enforces strict `Host`
     matching.
3. **No escape hatch (`KEPLOY_PROVEN=0`, `KEPLOY_STRICT_MOCK_WINDOW=0` removed):**
   - `KEPLOY_PROVEN` and `KEPLOY_STRICT_MOCK_WINDOW` are no longer read to
     disable proven exact serving or strict per-test mock window containment.
     Legacy fuzzy and lax fallbacks have been deleted rather than kept behind
     a flag.

## Breaking changes

### Passthrough / live-egress settings replaced by `mock.real`

The weakening settings that let calls bypass recording or mocking
(`--pass-through-ports` / `--passThroughPorts`, `--global-passthrough`,
`--opportunistic-tls-intercept`, and `--mocking=false` on `keploy record` and
`keploy test`, along with the `keploy.yml` keys `bypassRules`,
`record.passThroughPorts`, `record.passThroughHosts`, `globalPassthrough`,
`opportunisticTlsIntercept`, and `test.mocking: false`) have been **deleted**.

`keploy.yml`'s **`mock.real`** is now the single way to keep a dependency live
(reached for real, never recorded and never mocked) in both `keploy record` and
`keploy test`. Every other outgoing call is recorded and mocked.

- Passing a deleted CLI flag (`--pass-through-ports`, `--passThroughPorts`,
  `--global-passthrough`, `--opportunistic-tls-intercept`, `--mocking=false`)
  exits non-zero with a clear refusal pointing to `keploy.yml mock.real`.
- Leaving old passthrough keys in `keploy.yml` logs a
  `deprecated passthrough settings in keploy.yml are ignored` warning and
  ignores them (all unlisted destinations are recorded and mocked).
- `keploy mock`'s own `--pass-through-ports` (the application's ingress port)
  and Kubernetes Console / `k8s-proxy` recording-session telemetry-egress
  `passThroughPorts` / `passThroughHosts` rules are unaffected.

#### Before

```bash
keploy record -c "./app" --pass-through-ports 9094
keploy test   -c "./app" --pass-through-ports 9094
```

```yaml
# keploy.yml (before — deleted/ignored)
globalPassthrough: false
record:
  passThroughPorts:
    - port: 9095
      mode: skip
  passThroughHosts:
    - host: "*.telemetry.internal"
      mode: skip
bypassRules:
  - host: '^mtls\.internal$'
    port: 9097
```

#### After

```bash
keploy record -c "./app"
keploy test   -c "./app"
```

```yaml
# keploy.yml (after — list each destination reached for real in mock.real)
mock:
  real:
    - localhost:9094          # loopback dependency (127.0.0.1 and ::1)
    - 127.0.0.1:9097          # IP literal (e.g. pinned mTLS server, no TLS MITM)
    - auth.example.com:443    # DNS name + port
    - container:redis         # every container of the redis image repository
```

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
| `--remove-unused-mocks` | `test.removeUnusedMocks`, `removeUnusedMocks` | `keploy test` is non-destructive and never prunes mocks; remove the flag/key. |
| `--fallBack-on-miss` | `test.fallBackOnMiss`, `fallBackOnMiss` | Replay is always deterministic; remove the flag/key. |
| `--in-ci` | `inCi` | Read by nothing; remove the flag/key. |
| `--compare-all` | `test.compareAll`, `compareAll` | All response body types are always compared; remove the flag/key. |
| `--strict-failure` | `test.strictFailure`, `strictFailure` | Response failures are always `FAILED` (never demoted to `OBSOLETE`); remove the flag/key. |
| `--assert-dependencies` | `test.assertDependencies`, `assertDependencies` | Recorded per-test dependencies are always asserted; remove the flag/key. |
| `mock replay --strict` | `mock.strict`, `MOCK_STRICT` | `keploy mock replay` fails on every unanswered call by default; remove the flag/key/env. |
| `mock replay --run-only` | `mock.runOnly`, `MOCK_RUNONLY` | Select tests with your own test command; remove the flag/key/env. |
| *(no CLI flag)* | `test.strictMockWindow`, `strictMockWindow`, `KEPLOY_STRICT_MOCK_WINDOW` | Strict per-test mock window containment is always on; remove `strictMockWindow: false` and `KEPLOY_STRICT_MOCK_WINDOW=0`. |

> **Note:** `--ignore-ordering` / `test.ignoreOrdering` (default `true`) is **kept** and continues to control array/repeated-field order-insensitive response comparison. Pass `--ignore-ordering=false` (or set `test.ignoreOrdering: false` in `keploy.yml`) to enforce strict response array ordering.
>
> **Note:** `test.disableMockCorrelation` only applies to MongoDB v2 learned same-call echo variables (`integrations/pkg/mongo/v2`); legacy `Spec.Correlations` was removed in this release, so `test.disableMockCorrelation` has no effect on HTTP/gRPC/SQL mocks.
