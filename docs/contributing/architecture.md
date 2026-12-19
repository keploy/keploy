# Keploy architecture guide

**Audience**: engineers making their first change in `keploy/keploy` who
need the lay of the land before picking a file to edit. For the build,
lint, and commit rules, see `AGENTS.md` in the repository root; for
parser work specifically, see
[`parser-migration-guide.md`](parser-migration-guide.md) and
`pkg/agent/proxy/README.md`.

Last checked against main at `33aaa9a22`.

## The one-paragraph version

Keploy is a single Go binary. In record mode it runs your application
under a local agent that intercepts its TCP traffic, forwards the bytes
to the real dependency, and writes every exchange down as a Mock.
In test (replay) mode it runs the application again and answers those
calls from the recorded Mocks instead of the network, so the suite
runs offline and deterministically. Everything else — coverage,
contract checks, reports — hangs off those two verbs.

```mermaid
flowchart LR
    APP["Your application"] -->|"record: real traffic"| AGENT["Keploy agent<br/>(proxy + parsers)"]
    AGENT -->|"forwarded bytes"| DEP["Real dependency<br/>(DB, API, queue)"]
    AGENT -->|"Mocks"| DISK[("keploy/test-set-*/<br/>tests + mocks")]
    DISK -->|"test: recorded answers"| AGENT2["Keploy agent<br/>(mock serving)"]
    AGENT2 -->|"replayed responses"| APP
    APP -.->|"test requests"| AGENT2
```

## Process shape

```mermaid
flowchart TD
    MAIN["main.go<br/>root context, signal handling, exit code"] --> ROOT["cli.Root (cli/root.go)<br/>command tree + hardening"]
    ROOT --> PROVIDER["cli/provider<br/>flags, config, service wiring"]
    PROVIDER --> SERVICES["pkg/service/*<br/>record, replay, mock, report, ..."]
    SERVICES --> AGENT["pkg/agent<br/>control plane + proxy"]
    AGENT --> HOOKS["pkg/agent/hooks<br/>Linux: eBPF · other OSes: stub in this build"]
    SERVICES --> PLATFORM["pkg/platform/yaml<br/>testdb, mockdb, reportdb on disk"]
```

- `main.go` owns process-wide concerns: the cancellable root context
  (`utils.NewCtx`, SIGINT/SIGTERM), version/editorial build info, and
  mapping a run's outcome to the process exit code (`utils.ErrCode`).
- `cli.Root` builds the Cobra command tree. `cli/provider` parses
  flags and `keploy.yml`, then wires the concrete services in
  `cli/provider/core_service.go`. Services depend on small interfaces
  defined in their own package (`pkg/service/<name>/service.go`);
  implementations live under `pkg/platform/...`.
- Configuration reaches services through `config.Config`. Do not read
  `os.Getenv` in `pkg/service` or `pkg/core`; add a field, parse it in
  the provider, and thread it in. Precedence for viper-bound settings
  is flag, then environment, then `keploy.yml` — see
  [`docs/env-vars.md`](../env-vars.md) for the catalogued exceptions
  (it is the reference for every `KEPLOY_*` variable).

## The agent and the proxy

`pkg/agent` is the recording/replaying process. It exposes a
token-authenticated local control plane (`pkg/agent/routes`, own
`http.Server` with header/idle timeouts) that the CLI drives, and it
hosts the proxy in `pkg/agent/proxy`.

Interception is platform-specific and worth knowing before you test
anything locally: this repository's build intercepts natively on
Linux with eBPF (`pkg/agent/hooks/linux`, generated loaders from C
sources that live outside this repo). On macOS and Windows this build
cannot capture a natively-running app; the supported path there is
running the app in Docker and attaching Keploy to its containers
(also the only way the whole flow works on Apple Silicon in this
build). The Community/Enterprise builds ship userspace interceptors
for those platforms — see the platform table in `AGENTS.md`.

Inside the proxy, the V2 architecture separates byte movement from
parsing:

```mermaid
flowchart TD
    SOCK["Real sockets"] --> RELAY["relay goroutines<br/>sole writers: read, stamp time, write, tee"]
    RELAY --> FAKE["FakeConn pair<br/>chunks with read/write timestamps"]
    FAKE --> SUP["supervisor.Run<br/>panic firewall · hang watchdog · memory cap"]
    SUP --> PARSER["parser RecordOutgoing / replay side"]
    PARSER --> EMIT["session.EmitMock / mock serving"]
    EMIT --> STORE["syncMock + mockdb<br/>keploy/test-set-*/mocks"]
```

- `relay/` owns the real sockets and stamps timestamps at the socket
  boundary, so parsers cannot skew them by buffering.
- The supervisor isolates parsers: a panic or hang in one protocol
  parser drops that connection's partial mocks and falls back to
  passthrough instead of breaking the application.
- `syncMock` coordinates which recorded Mocks the agent may serve
  during replay (windows, consumption, training-off states). Most
  replay-correctness bugs live in the interaction between the
  supervisor, `syncMock`, and the matcher — read
  [`docs/explanation/mock-lifetimes.md`](../explanation/mock-lifetimes.md)
  before changing lifetime behaviour.

## Parsers and the private split

Protocol parsers live in `pkg/agent/proxy/integrations` (`http`,
`mysql`, `generic`, `sigv4`, ...), with Postgres/MySQL generations
side by side (`v2`, `v3`). Some parsers are private:
`keploy/integrations` is fetched at CI/build time and registered via
a generated `extraparsers.go` (`setup-private-parsers` composite
action) so the public module graph never names it. If a function you
expect is missing in a clean clone, check whether it lives behind
that seam before assuming it does not exist. New parsers should
target the V2 contract — see the migration guide linked above.

## Matching: from recorded Mock to served answer

`pkg/matcher` decides whether a live request may be served a recorded
Mock. HTTP matching (`pkg/matcher/http`) is strict field comparison
with learned noise excused; gRPC has its own matcher
(`pkg/matcher/grpc`); `pkg/matcher/learn` learns which request fields
vary harmlessly and stamps them as noise on the recording. A name is
treated as secret-valued (`pkg/secretname`) so learned lines and
container fingerprints redact it instead of persisting it.

```mermaid
flowchart LR
    LIVE["Live request"] --> MATCH{"pkg/matcher<br/>strict compare + learned noise"}
    MATCH -->|"match"| SERVE["Serve recorded response<br/>(cursor/saturate for stateful deps)"]
    MATCH -->|"no match"| MISS["Miss: fail, or pass through<br/>per mode and switches"]
    SERVE --> COMPARE["Response comparison<br/>assertions, json_equal, ..."]
```

Two switches change matching semantics globally and surprise newcomers:
`KEPLOY_STRICT_MOCK_WINDOW` (per-test window containment of Mocks) and
the proven/exact serving model (`KEPLOY_PROVEN`, `pkg/provenswitch`).
Both are catalogued in `docs/env-vars.md`; read those entries before
debugging a match.

## Services

Each verb is a package under `pkg/service` behind a small interface:

| Package | Verb | Notes |
|---|---|---|
| `record` | `keploy record` | Runs the app under the agent, persists test-sets. |
| `replay` | `keploy test` | Replays test-cases, serves Mocks, writes reports; the only place that sets the non-zero exit code for failed runs. |
| `mock` | `keploy mock ...` | Universal-mocker record/replay/status surface over the same agent. |
| `report` | `keploy report` | Renders a finished run as text, `junit`, or NDJSON `json`. |
| `contract` | `keploy contract` | OpenAPI generation and contract testing. |
| `tools` | `normalize`, `sanitize`, `templatize` | Post-processing of recorded test-sets. |
| `import` / `export` | `keploy import` / `export` | Postman/HAR import, test-set portability. |
| `runner`, `agent` | shared plumbing | App lifecycle; agent session/staging glue. |

## On-disk layout

Persistence is `<project>/keploy/` (override with `--path`):

```text
keploy/
├── test-set-0/
│   ├── tests/test-1.yaml        # one Test-Case per file
│   └── mocks.yaml               # or mocks/ (gob) for large sets
├── test-set-1/ ...
└── reports/
    └── test-run-0/
        ├── test-set-0-report.yaml
        └── coverage.yaml        # when coverage is enabled
```

`pkg/platform/yaml` owns these formats (`testdb`, `mockdb`,
`reportdb`, `configdb`): test-cases, Mocks, and reports are plain
YAML for diffability, with gob for large mock sets. The gob wire
names are pinned (`pkg/models/gob_register_test.go`) precisely
because renaming a type would silently break existing recordings —
treat any identifier in that file (and the `pkg/models/postgres`
registrations) as frozen. The top-level `status:` field of a
`*report.yaml` (`PASSED`/`FAILED`) is the ground truth CI scripts
grep for after a run.

## Coverage, contract, and telemetry

- **Coverage** (`pkg/platform/coverage`): per-language collectors
  (Go, Java/JaCoCo, JavaScript, Python, C#) run the app's coverage
  tooling during replay and merge into `coverage.yaml`. Coverage is
  best-effort: failures degrade to "skipped", never fail the run.
- **Contract** (`pkg/service/contract`): OpenAPI generation/testing
  over recorded traffic; still partly a local-filesystem prototype —
  check the package TODOs before building on it.
- **Telemetry** (`pkg/platform/telemetry`): opt-out via
  `--disable-tele` / `KEPLOY_DISABLETELE` / `DO_NOT_TRACK`
  (precedence in `docs/env-vars.md`). No telemetry payload should
  ever carry recorded traffic or secrets.

## Where things break, and how to test them

Unit coverage is deliberately sparse and strongest at pure-logic
boundaries (matchers, decoders, YAML codecs, config resolution):
write table-driven tests there, including negative cases. Behaviour
that crosses a process or network boundary is verified end-to-end
against the sample apps in the `samples-*` repositories, driven by
the scripts in `.github/workflows/test_workflow_scripts/` — those
scripts record with one binary and replay with another, which is
also how mock-format compatibility between releases is enforced.
Fuzz targets follow the same split: native `Fuzz*` tests near the
decoder, black-box lanes in CI.

When a change surprises you locally, check in this order:

1. **Platform**: are you on a path this build can capture at all
   (the table in `AGENTS.md`)?
2. **Switches**: `KEPLOY_STRICT_MOCK_WINDOW`, `KEPLOY_PROVEN`, mock
   format (yaml/gob) — each changes matching or persistence
   semantics silently from config reading alone.
3. **Lifetimes**: is the Mock session-, connection-, or per-test
   scoped (`pkg/models/lifetime.go`, `docs/explanation/mock-lifetimes.md`)?
   Most "mock served to the wrong test" bugs are lifetime bugs.
4. **Private parsers**: does the behaviour live in
   `keploy/integrations` (absent from a clean clone) rather than in
   the code you are reading?

## Further reading

- `AGENTS.md` (repo root) — build/lint/test commands, conventions,
  CI layout, and the "where to look first" table.
- `docs/env-vars.md` — every environment variable, pinned to code.
- `docs/explanation/mock-lifetimes.md` — Mock lifetime semantics.
- `pkg/agent/proxy/README.md` — the V2 record-path architecture.
- `docs/contributing/parser-migration-guide.md` — porting a parser
  to the V2 FakeConn + supervisor contract.
