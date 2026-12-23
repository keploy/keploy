# Environment variables

Canonical listing of env vars keploy reads that are not already
documented in CLI help or `keploy.yml`. If you add a new variable,
please document it here so reviewers and operators have one place
to find env-var knobs. Commands and flags that are easy to miss in
`--help` are listed in [cli-surface.md](cli-surface.md).

For a key viper loads in `cli/provider/cmd.go`, the order is an explicit
flag, then the environment variable, then `keploy.yml` and the override
file, then the default. Exporting a variable is process-global: it leaks
into every keploy invocation that shell spawns.

These do not follow that order:

- The four `KEPLOY_RECORD_*` buffer variables overwrite an explicit flag
  when they parse. See Record buffer overrides.
- `KEPLOY_MOCK_FORMAT`, when set, wins over `record.mockFormat`.
- `KEPLOY_STRICT_MOCK_WINDOW` is read once at process start. `0`,
  `false`, `no`, or `off` forces strict containment off and wins over
  `test.strictMockWindow`.
- A `KEPLOY_APPNAME` that is only whitespace is ignored. A name wins
  over `keploy.yml`. `--app-name` wins when it names an app.

Viper binds flat config keys with the prefix `KEPLOY_` (`AutomaticEnv`).
`appName` is `KEPLOY_APPNAME`. Nested keys are not rewritten, so
`report.format` is not `KEPLOY_REPORT_FORMAT`. The deleted key `inCi`
is still bound that way (`KEPLOY_INCI`); see removed names. The sections
below are the variables read with `os.Getenv` on top of that binding,
plus names still recognised only so a stale value can warn.

## Recording

### `KEPLOY_MOCK_FORMAT` — `yaml` \| `gob`

Selects the on-disk mock format written during `keploy record`. Reader
paths auto-detect by file extension; `mocks.gob` is preferred when
both exist in the same test-set directory.

| Value | On-disk file | Notes |
|---|---|---|
| unset / `yaml` | `mocks.yaml` | Default. Human-readable. Compatible with all existing keploy tooling, CI diffs, and PR review workflows. |
| `gob` | `mocks.gob` | Binary. ~28% CPU saving on the record client at high throughput. Not grep/diff-friendly. Has no cross-Go-version stability contract — a `gob.Register`-dependent struct change in `pkg/models/*` may break replay of older `mocks.gob` files. Magic-header versioned (`keploy-gob-v1`); breaking changes bump the suffix and old files fail fast at read time. |

**Config-file equivalent:** `record.mockFormat` in `keploy.yml`. Env
var takes precedence when set.

Example:

```bash
# Ad-hoc run with gob
KEPLOY_MOCK_FORMAT=gob keploy record -c "./my-app"

# Or via keploy.yml for a permanent team default
record:
  mockFormat: gob
```

### `GOMEMLIMIT_MB` — positive integer

Sets a soft GC memory limit on the keploy record agent. Upstream
memory-aware work; unchanged by this PR.

### `KEPLOY_UI_CAPTURE_ID`, `KEPLOY_UI_SESSION_NONCE`, `KEPLOY_APP_ORIGINS` — UI join

Set together by whatever starts BOTH halves of a UI capture — the browser
recorder and `keploy record`. They tell the recorder that this recording
belongs to a browser session, so it can write a join annotation onto the
test-set it produces.

| Variable | Required | Meaning |
|---|---|---|
| `KEPLOY_UI_CAPTURE_ID` | yes | Which browser capture session this test-set pairs with. |
| `KEPLOY_UI_SESSION_NONCE` | yes | Proves both halves came from the SAME run. Without it, replaying one scenario twice produces two test-sets that both "match" a single browser capture. |
| `KEPLOY_APP_ORIGINS` | no | Comma-separated origins the app is served from, e.g. `https://app.example.com,https://cdn.example.com`. Empty entries are dropped. |

Setting **either** of the first two switches the feature on. If only one
is set the recording still runs, and the annotation is refused with a
diagnostic that names the VARIABLE to go and look at, not the field it
maps to — a half-configured join is not silently treated as "no join
requested". For a refusal no single variable explains (an implausible
clock reading, an unknown key spec, a malformed origin) the diagnostic
lists all three rather than guessing.

`KEPLOY_APP_ORIGINS` carries the prefix deliberately. An unprefixed name
is one an application may well define for itself, and keploy reads its
environment from the same shell, CI job or pod spec that configures the
app — so a value meant for the application would be picked up as though
it were meant for us, and published in an annotation.

#### What lands on disk

The annotation is written into the test-set's `config.yaml`, under the
namespaced metadata key `io.keploy.ui-join/v1`:

```yaml
metadata:
    io.keploy.ui-join/v1:
        appOrigins:
            - https://app.example.com
        canonicalKeySpec: canonical-key.v1
        captureId: cap-0000000000000001
        ingressPorts:
            - 8080
        sessionNonce: nonce-0000000000000001
        specVersion: 1
        t0WallMs: 1700000000000
        t1WallMs: 1700000060000
```

That is the real on-disk shape, generated through the same encoder the
recorder writes with rather than hand-typed: keys in alphabetical order,
four-space indent, block sequences. Only the values differ from a real
run.

`t0WallMs` is when capture began and `t1WallMs` when it stopped, both in
epoch milliseconds; `ingressPorts` lists the ports ingress was OBSERVED
arriving on.

Three things worth knowing about those values:

- **`ingressPorts` is observed, not configured.** It lists ports traffic
  actually arrived on, so an exchange on a port nothing was seen on is
  classified `NO_INGRESS_OBSERVED` rather than silently failing to join.
- **`t0WallMs` is when CAPTURE began, not when the process started.** It
  excludes agent bring-up always. It excludes the app's own boot ONLY
  under docker-compose, where keploy does not start the app; for every
  other command type the app is started after this stamp, so its boot
  falls INSIDE the span. It exists for clock-skew estimation against the
  browser, so it is kept as milliseconds rather than reformatted through
  a date type.
- **An empty `appOrigins` is legal.** A page with no usable origin — a
  sandboxed iframe, a `data:` or `file:` URL — is *correctly recorded and
  cannot be joined*. That is a different thing from a broken record, and
  consumers must not treat it as one.

Nothing else reads these variables, and `keploy record` behaves exactly as
before when none is set.

## The agent

### `KEPLOY_AGENT_TOKEN` — the agent's control-plane token

The token the keploy agent requires on every call to its control-plane API
but `/agent/health`, and the one a keploy process presents to the agent it
drives. Keploy mints one per run and hands it to every agent it starts
(natively through a private token file, to the `docker run` alias and the
compose agent service through this variable); k8s-proxy gives each agent it
starts its own, from a Secret. Set it yourself only to run `keploy agent`
(or the agent image) by hand: set it to a random value, for example
`openssl rand -hex 32`, and give the keploy that drives the agent the same
value.

An agent started without a token refuses to start, exits non-zero, and says
what to do, unless `KEPLOY_AGENT_INSECURE_NO_AUTH` is set to `true` (DaemonSet
node agents started with `KEPLOY_DAEMONSET_ENABLED=true` bind no control-plane
API and start without one).

### `KEPLOY_AGENT_INSECURE_NO_AUTH` — `true`

The explicit opt-out: an agent started with no token at all serves its
control-plane API to any caller that can reach its port, and says so at WARN.
Only the exact value `true` counts; any other value is refused, naming it. It
never overrides a token the agent was handed (the agent says it is ignored),
and it does not cover a token file the agent cannot read. No keploy launcher
sets it. Default: unset.

### `KEPLOY_HOST_NETWORK` — `1` \| `true`

Marks a containerized agent (`--is-docker`) running in the host network
namespace (`docker run --network host` or a Kubernetes `hostNetwork: true`
sidecar). Values `1` and `true` (case-insensitive) enable it; default: unset.

**Bind-policy behavior:** Native Keploy runs (`record`, `test`, `agent`) bind
all internal listeners (proxy, DNS, and the agent control-plane HTTP server)
to loopback (`127.0.0.1` / `::1`) only, never wildcard `0.0.0.0` / `::`. To
reach a remote or containerized agent:

- **Docker bridge:** publish the container port (`docker run -p ...`); inside
  a bridge container Keploy binds its UP non-loopback container interface
  addresses (skipping any unbindable addresses such as tentative IPv6) plus
  `127.0.0.1`.
- **Host-network container / Kubernetes `hostNetwork: true` sidecar:** set
  `KEPLOY_HOST_NETWORK=1` so the proxy and DNS listeners stay on loopback
  rather than exposing a host LAN IP, and pair with `KEPLOY_POD_IP` if the
  control-plane HTTP server must be reachable from outside the pod.

DaemonSet node agents started with `KEPLOY_DAEMONSET_ENABLED=true` keep their
node/container proxy IP for cross-netns pods and bind no control-plane HTTP
server.

### `KEPLOY_POD_IP` — concrete IP address

Optional Kubernetes pod IP (typically populated from the downward API
`status.podIP`) for containerized agents (`--is-docker`). When set to a
concrete non-wildcard IPv4 or IPv6 literal, the agent control-plane HTTP
server binds `127.0.0.1` plus `KEPLOY_POD_IP` without opening a wildcard
`0.0.0.0` listener (and without binding arbitrary host interfaces when
`KEPLOY_HOST_NETWORK=1` is set). Default: unset.

## Profiling / diagnostics

### `PPROF_PORT` — positive integer (keploy OSS)

Starts `net/http/pprof` on `localhost:<port>`. Default: unset (no
server). Both the record client and its spawned agent share one
binary and would collide on a single port — on keploy OSS the same
`PPROF_PORT` drives whichever process reads it first; on enterprise
the agent uses `PPROF_AGENT_PORT` instead (see enterprise docs).

Bound to `localhost` only; do not rely on this for multi-host
profiling.

## What we deliberately did NOT add

### `GOMAXPROCS` cap as a keploy default

Considered: an automatic `runtime.GOMAXPROCS(2)` in low-latency mode
recovered ~30% throughput + 27% p50 in one benchmark. Rejected as a
default because the win comes from taking cores *away* from keploy on
saturated hosts — well-provisioned hosts lose throughput ceiling.
Users who need it should set Go's standard `GOMAXPROCS` env var
themselves, the same way they would for any Go process.

### Env-var-only mock format selection (no config field)

Initially the only switch. Upgraded to `record.mockFormat` in
`keploy.yml` because an env var is process-global: exporting it in
a shell leaks into standard-mode recordings too. The config field is
scoped to the specific run and visible at code-review time in the
keploy config.

## Replay

### `KEPLOY_STRICT_MOCK_WINDOW`

Read once, at process start (`pkg/util.go`). A later change in the
same process does nothing.

| Value | Effect |
|---|---|
| `1`, `true`, `yes`, `on` | Force strict mock-window containment on. |
| `0`, `false`, `no`, `off` | Force it off. This wins over `test.strictMockWindow` and over the per-call flag. |
| anything else, or unset | Follow `test.strictMockWindow`. The shipped default is strict **on**. |

Strict mode drops a per-test mock whose request timestamp falls outside
the test window, instead of promoting it into the cross-test pool.
Session-lifetime and connection-lifetime mocks are never dropped for
this reason. Opt out with `KEPLOY_STRICT_MOCK_WINDOW=0` or with
`test.strictMockWindow: false` in `keploy.yml`.

### `KEPLOY_MEMORY_LIMIT_BYTES` — container limit, bytes (agent)

The container memory limit in bytes, injected by the deployment
(downward API) into replay sidecars and DaemonSet agents
(`pkg/agent/memoryguard/limit.go`). The agent checks it before the
cgroup files, so a `hostPID` pod whose `/proc/self/cgroup` resolves to
the root cgroup still reads its authoritative limit (the budget source
is reported as `env-memory-limit`). It feeds the mock budget's
effective limit: for limits over 512 MiB, `min(70% of limit,
limit − 512 MiB)`; at or below 512 MiB, 70% of the limit (nothing is
subtracted).

Only a positive decimal byte count counts. Unset, empty, `max`, zero
or negative, unparsable, or at or over 4 PiB (`1<<52`, where a cgroup
limit reads as no limit) is ignored and the agent falls through to
cgroup v2 `memory.max`, then v1 `memory.limit_in_bytes`. No CLI flag
or `keploy.yml` key sets it.

### `KEPLOY_MOCK_RESIDENT_BUDGET` — mock residency override

Overrides the mock residency budget B in the agent
(`pkg/agent/proxy/mock_budget.go`). Default B is 30% of the effective
`GOMEMLIMIT` (explicit `GOMEMLIMIT` if set, clamped to the
cgroup-derived limit above; with no limit source at all, a 1 GiB
container default derives a 512 MiB effective limit, so the default
B is 153.6 MiB).

| Value | Effect |
|---|---|
| `40%` | That percentage (greater than 0, at most 100) of the effective limit. |
| `300MiB`, `314572800` | Absolute bytes; IEC (`MiB`, `GiB`) and SI (`MB`, `M`) suffixes parse. |

Unset or empty keeps the default. An invalid value — including a
percentage outside (0, 100] — is ignored with one warning naming the
fallback, never a zero budget.

### `KEPLOY_MOCK_WINDOW` — mock window kill switch

`off`, `0`, `false`, or `no` (any case, surrounding spaces ignored)
disables the delta-retain and window paths and restores the full
per-test restage (`MockWindowDisabled` in
`pkg/agent/proxy/mock_budget.go`). Unset, or any other value, keeps
the window enabled: on is the default.

### `KEPLOY_AGENT_OWNS_CONSUMED` — experimental, default off

`1` or `true` (any case) makes the agent apply its own consumed-mock
history instead of the CLI re-sending that map on every test case
(`pkg/service/replay/replay.go`). Any other value leaves the default,
which is off.

If the agent is replaced mid-run, the flag stops applying for the
rest of the run: the CLI's map is the only complete record, and keploy
sends that instead. A retry that rewound the CLI's map stops it only
within that test set (the agent's own history is not rewound, so it
would filter against the previous cycle): once the next test set's
`MockOutgoing` has been answered, the agent's per-set history has been
reset and agent-owned history resumes.

### `KEPLOY_CARRY_OVER_CAP_MIB` — positive integer, MiB

Bounds (in MiB) what the carry-over mock tier holds in the agent
(`pkg/agent/proxy/carryover.go`). Default 16 MiB. A positive integer
replaces the cap; unset, non-positive, or unparsable keeps 16 MiB.
Above the cap, carry-over stops in recorded order: the
earliest-recorded mocks are kept.

### `KEPLOY_PROVEN`

Staging switch for the proven model. The CLI reads it. The agent does
**not** inherit it: an agent takes the switch only from the `--proven`
flag of the keploy that started it. `KEPLOY_PROVEN` in the agent's own
environment is ignored, and the agent warns. Not a user setting.

With the switch on, `keploy test --compare-all` is implied for response
bodies (every body is compared), and the PostgreSQL v3 time-slice
fallback serves only the recording of the live values. See
`pkg/provenswitch`.

### `KEPLOY_EXACT_VIEW_VERIFY`

`1` turns on verify mode for the exact view: each kept read is
recomputed, and a difference fails the read (`pkg/agent/proxy/integrations/verify.go`,
read in `init`). The agent also takes this from `--exact-view-verify`,
which the client passes. Off in a user's run. CI lanes under the proven
switch set it.

### `KEPLOY_DISABLE_PARSING`

Kill switch for parser dispatch in record mode
(`pkg/agent/proxy/util/kill_switch.go`). Read at process start.
`1`, `true`, or `yes` (any case, surrounding spaces ignored) routes new
connections to raw passthrough and skips parser matching. On Unix, `SIGUSR1` trips the same switch, as
does the admin endpoint. User traffic keeps flowing. Also named in
`pkg/agent/proxy/README.md` and `docs/contributing/parser-migration-guide.md`.

### Report format

Only `keploy report` uses this. Accepted values are `text` (the
default), `junit`, and `json`.

Precedence:

1. `--format`, when it is passed.
2. `REPORT_FORMAT`, when it is set. `BindFlagsToViper` binds the flag
   to that name (`utils/utils.go`), and viper reads a bound variable
   before the config file.
3. `report.format` in the override file beside the application, then
   `report.format` in `keploy.yml`. The override is merged over the
   base file, so it wins where both set the key.
4. `text`.

`KEPLOY_REPORT_FORMAT` is not read. AutomaticEnv has no key replacer, so
the nested key `report.format` is looked up as `KEPLOY_REPORT.FORMAT`,
which is not a usable variable name.

### `KEPLOY_APPNAME`

Viper binding of the `appName` config key. A value that is set and
contains only whitespace is ignored, with a warning, and the run uses
`keploy.yml`, else the git repository or folder name
(`cli/provider/cmd.go`). A non-blank value names the app and wins over
`keploy.yml`. `--app-name` still wins over both when it names an app.

### Record buffer overrides

These override the yaml and flag values for `record.recordBuffer` when
set (`config.RecordBuffer`, resolved in `cli/provider/cmd.go`):

| Variable | Flag | Meaning |
|---|---|---|
| `KEPLOY_RECORD_MAX_MEMORY_PER_CONN` | `--max-memory-per-conn` | Bytes the recorder may hold per connection. Zero uses the relay default (64 MiB). This is the cap that refuses a chunk (`per_conn_cap`). |
| `KEPLOY_RECORD_QUEUE_SIZE` | `--queue-size` | Slots in the recorder-to-parser hand-off. Zero uses 1024. It does not bound the byte cap. |
| `KEPLOY_RECORD_CONSUMER_STALL_GRACE` | `--consumer-stall-grace` | How long a closing connection waits on a parser that stopped draining. |
| `KEPLOY_RECORD_HALF_CLOSE_GRACE` | `--half-close-grace` | How long a half-closed connection keeps copying the other direction while idle. Default 10s. Negative disables half-close. |

### PostgreSQL v3 time-slice fallback

`disablePgTimeSliceCohort: true` in `keploy.yml` turns the fallback off
for the project. That is the setting replay reads (`config/config.go`).
Nothing in this repository reads `KEPLOY_PG_V3_TIMESLICE_COHORT`; see
removed names below.
Under `KEPLOY_PROVEN=1` the fallback, when it is left on, serves only
the recording of the live values.

`~~KEPLOY_PG_NULL~~` is a legacy on-disk sentinel for SQL NULL in old
Postgres recordings (`pkg/models/postgres_v3_cell.go`). It is not an
environment variable.

### MySQL post-TLS greeting wait

Both are millisecond integers, `>= 0`. A missing or unparsable value
keeps the default (`pkg/agent/proxy/integrations/mysql/recorder/record_v2.go`).

| Variable | Default | Meaning |
|---|---|---|
| `KEPLOY_MYSQL_POSTTLS_STASH_WAIT_MS` | 30000 | Overall wait for a pre-TLS greeting when nothing is cached. `0` is one immediate check. |
| `KEPLOY_MYSQL_POSTTLS_STASH_PRIMARY_MS` | 8000 | Wait for this connection's own raw leg before falling back to a cached greeting. Capped at the overall wait. |

## The agent, Docker, and Kubernetes

These are set by the launcher (compose, the Kubernetes webhook, or
k8s-proxy), not by a shell one-off, unless a row says otherwise.

### `KEPLOY_DAEMONSET_ENABLED`

Already named under `KEPLOY_AGENT_INSECURE_NO_AUTH`. Only the exact
value `true` marks a DaemonSet node agent (`cli/agent.go`). That agent
binds no control-plane API and can start without `KEPLOY_AGENT_TOKEN`.
The same value selects DaemonSet mode for eBPF launch detection.

### `KEPLOY_AGENT_HEALTHCHECK_START_PERIOD_SECONDS`

Compose healthcheck `start_period` for the agent container
(`pkg/platform/docker/docker.go`). Default 600. A positive integer
replaces it. Zero, negative, or unparsable keeps 600. The container
becomes healthy as soon as the ready file appears, so a larger window
does not slow a healthy start. It only bounds an agent that stays
alive without ever becoming ready.

### `KEPLOY_INDOCKER`

`true` (that exact string, compared case-sensitively in `main.go`)
marks the containerized agent. It suppresses a second copy of banners
the host process already printed. `pkg/service/tools/tools.go` treats
any non-empty value as "in Docker" for one tool path; launch-mode
detection (`pkg/agent/bpfsafety`) accepts `true` in any case.

### `KEPLOY_POD_UID`, `KEPLOY_APP_CONTAINER_NAME`, `KEPLOY_COMPOSE_MODE`

Launch-mode signals, read with `KEPLOY_INDOCKER` (`DetectMode` in
`pkg/agent/bpfsafety/grace_linux.go`):

- `KEPLOY_INDOCKER=true` and a non-empty `KEPLOY_POD_UID` is a
  Kubernetes sidecar.
- `KEPLOY_INDOCKER=true` plus a non-empty `KEPLOY_APP_CONTAINER_NAME`,
  or `KEPLOY_COMPOSE_MODE=true`, is compose mode.
- `KEPLOY_INDOCKER=true` alone is Docker mode.

### `KEPLOY_LAUNCH_MODE`

Explicit override of that detection, lower-cased and trimmed.
Accepted values: `daemonset`, `k8s-sidecar`, `k8s-replay`, `sidecar`,
`compose`, `docker`, `native`. Anything else is ignored and detection
continues. It does not look at `KUBERNETES_SERVICE_HOST`.

### `KEPLOY_TARGET_CONTAINERS`

Set by the enterprise webhook for low-latency per-container targeting.
Non-empty skips the `sys_enter_socket` PID auto-registration, the same
way `KEPLOY_DAEMONSET_ENABLED=true` does, so sibling containers in the
pod are not recorded (`pkg/agent/hooks/linux/hooks.go`).

### `KEPLOY_DOCKER_CONTEXT`, `KEPLOY_DOCKER_CONTEXT_HOST`

Set by keploy when it takes `DOCKER_HOST` from a Docker context
(`pkg/platform/engine/dockercontext.go`), so a later message can say
which context the endpoint came from. `KEPLOY_DOCKER_CONTEXT_HOST` is
the `DOCKER_HOST` value that was taken. A context name is trusted only
while `DOCKER_HOST` is still that value. Not a knob to set by hand.
The Docker CLI's own variable remains `DOCKER_CONTEXT`.

### `KEPLOY_CA_KEY_DIR`

Agent-only directory for the MITM CA private key, so the key survives
an agent-container restart in the same pod (`pkg/agent/proxy/tls/castore.go`).
The webhook sets it to a sidecar-only emptyDir. It must not point at
`/tmp/keploy-tls`, which the application can read. Unset, the agent
keeps the key in memory.

### `KEPLOY_KUBE_SA_SOURCE`, `KEPLOY_KUBE_SA_DIR`, `KEPLOY_KUBE_SA_NAMESPACE`, `KEPLOY_KUBE_SA_COPY`

How an in-cluster agent rebuilds the application's ServiceAccount
directory so `ca.crt` contains the cluster CA and keploy's CA
(`pkg/agent/proxy/tls/kube_serviceaccount.go`). Without
`KEPLOY_KUBE_SA_DIR` this does nothing.

| Variable | Meaning |
|---|---|
| `KEPLOY_KUBE_SA_SOURCE` | Where the application's own ServiceAccount files are mounted, at the same path in the app and in the agent. |
| `KEPLOY_KUBE_SA_DIR` | The agent's mount of the directory the app sees at its ServiceAccount path. |
| `KEPLOY_KUBE_SA_NAMESPACE` | When set, written as the `namespace` file instead of a link. A replay pod in another namespace sets the app's own namespace. |
| `KEPLOY_KUBE_SA_COPY` | `true` copies the source files and refreshes them, instead of symlinking. Used for a replay pod. |

### `KEPLOY_SIDECAR_DRAIN_SECONDS`

Graceful-shutdown drain for an injected sidecar (`utils/ctx.go`).
A positive integer is a wait of that many seconds before cancel.
Unset, non-numeric, or non-positive means no wait, which is the
historical cancel-immediately behaviour.

### `KEPLOY_ASYNC_LANES`

Wire contract for a recording's async-egress lanes
(`pkg/models/asynclanes_env.go`). Base64-encoded JSON of `[]AsyncLane`.
Empty means async is off. A producer that has the lanes (k8s-proxy)
sets it; an in-cluster agent has no `keploy.yml` and reads it at
startup into `config.Config.Async.Lanes`.

### eBPF host bpffs

`KEPLOY_HOST_BPFFS` overrides the host bpffs mount path.
`KEPLOY_HOST_BPFFS_DEV` is a non-zero decimal `st_dev` identifier for
the host bpffs that the supervisor captured, tried before `/sys/fs/bpf`
(`CaptureHostBPFFSDev`); a path or any non-integer value is ignored.
`KEPLOY_ALLOW_UNPROTECTED_TRAMPOLINES=1` turns crash protection off
and warns. The messages and the mount layout are in
[kernel-safety.md](kernel-safety.md).

### `KEPLOY_DEBUG_FILE`

Path of a debug-level log file (`main.go`). Opened only when this
process's own arguments include `--debug` or `--debug-file`. In
compose mode the agent path is `/keploy-host/agent-debug.log`, and
the agent rotates a copy into each test set. Before opening, keploy
adds the file's basename to that folder's `.gitignore`. If the
gitignore cannot be written, or the file cannot be opened, the run
continues without the debug file.

### `KEPLOY_DEBUG_FORCE_PAUSE`

Debug only. `<from>:<to>` with `1 <= from < to` pauses recording as
the agent reads its from-th ingress HTTP/1 request and ends the pause
at the to-th (`pkg/agent/memoryguard`). Read once when the agent
starts. A value that does not parse is ignored, with a warning. Compose
forwards it into the agent container. Not for a recording you keep.

### `KEPLOY_DEBUG_PARSER_LAG`

Debug and end-to-end tests. A positive Go duration (`5s`) makes every
recorded connection's parser run that far behind its traffic
(`pkg/agent/proxy/capture_watermark.go`). Unset adds no lag. A
non-positive or unparsable value is ignored, with a warning.

### `KEPLOY_PROBE_FANOUT`

`1` enables `[PROBE/proxy]` and `[PROBE/dial]` logs, read once at
first use (`pkg/agent/proxy/proxy.go`). For diagnosing a parallel TLS
fan-out stall. Off otherwise.

## Mock mode and the proven wire

Exported into the wrapped test process only in mock mode. A record or
test of an application is not given these (`pkg/platform/http/agent.go`).

| Variable | Meaning |
|---|---|
| `KEPLOY_MOCK_AGENT` | Base URL of the agent the wrapped runner calls, `http://localhost:<port>`. |
| `KEPLOY_MOCK_AGENT_TOKEN` | Credential for that caller's scope API. Separate from `KEPLOY_AGENT_TOKEN`, which an agent would adopt as the token it enforces. |
| `KEPLOY_MOCK_SESSION` | `record` or `replay`, matching the mode. |
| `KEPLOY_MOCK_PROJECT` | Named in a comment on the proven-switch project folder (`pkg/service/agent/key_folder.go`) as the directory keploy would tell the test command. This tree neither sets nor reads it. Do not rely on it until a caller does. |
| `KEPLOY_TEST_PID` | Pid of the process that claimed the run, so helpers it starts do not claim again (`pkg/models/scope_v1.go`). Keploy removes an inherited value from each command it wraps. |
| `KEPLOY_TIME_FILE` | Clock record a frozen run's processes read. Empty when this agent does not freeze the clock. The enterprise build implements it (`pkg/service/agent/scope_clock.go`). |
| `KEPLOY_SHIM_CTRL` | Part of the native instrumentation launch line keploy builds (on macOS, next to `DYLD_INSERT_LIBRARIES`). It is not the user's command, and it is not a knob to set. |

## Telemetry

### `KEPLOY_DISABLETELE`

The viper binding of `disableTele`: an explicit `--disable-tele` wins
over it, and it wins over `disableTele` in `keploy.yml`. A true value
(`1`, `t`, `T`, `TRUE`, `true`, `True`) turns telemetry off, but
`false` is not inert — it overrides `disableTele: true` in
`keploy.yml` and turns telemetry back on. Only `DO_NOT_TRACK` and
`--disable-tele` are pure off switches: neither can turn telemetry on.
Nothing here writes `keploy.yml`.

### `KEPLOY_TELEMETRY_URL`

Sink used instead of `https://telemetry.keploy.io/analytics`, read once
at startup (`pkg/platform/telemetry/telemetry.go`). A local receiver is
the intended use (`http://localhost:3030/analytics`). A test binary
refuses to send to `telemetry.keploy.io` whatever this is set to.

### `KEPLOY_INTERNAL`

`1` or `true`, any case, surrounding spaces ignored, marks the run as
keploy's own (`pkg/platform/telemetry/internal.go`). Events then carry
`meta.internal` and are left out of user counts. Any other value is a
user's run. Keploy's CI sets it. The agent does not inherit the
variable through sudo; the client passes `--keploy-internal`, or
`KEPLOY_INTERNAL=1` on a container agent. Not a user setting.

### `KEPLOY_INVOKER`

What started the CLI, as that tool says. `ci` means a CI job, even
when the job's container has none of its runner's variables.

## Removed names

Still recognised so a stale value warns. They do not change behaviour.
Do not set them.

| Variable | What happens |
|---|---|
| `KEPLOY_AGENT_READY_TIMEOUT` | Nothing reads it. If it is set, keploy warns that the wait follows the agent's start progress instead of a wall-clock timeout (`cli/provider/agent_ready.go`). |
| `KEPLOY_NEW_RELAY` | Removed. If it is set, the proxy warns and ignores it. A stale value does not select an old parser. To skip parsing, use `KEPLOY_DISABLE_PARSING=1` (`pkg/agent/proxy/proxy.go`). |
| `KEPLOY_INCI` | Deleted config key `inCi`, still bound by viper (`KEPLOY_INCI`, `--in-ci`, `keploy.yml`) but read by nothing in this repository. Only under `KEPLOY_PROVEN` is a set value ignored with one warning naming it (`cli/provider/deleted.go`); without the switch it is kept in the config and unused. |
| `KEPLOY_PG_V3_TIMESLICE_COHORT` | Old comments called `=0` a process-wide off switch for the PostgreSQL v3 time-slice fallback. Nothing in this repository reads the name, so setting it leaves the fallback on. Set `disablePgTimeSliceCohort: true` in `keploy.yml`. |

## Names that are not environment variables

`KEPLOY_FLAG_INGRESS_HOLD` and `KEPLOY_FLAG_INGRESS_STEER` appear in
comments in `pkg/agent/hooks/structs/structs.go`. They name bits in the
eBPF header `k_helpers.h`, not `os.Getenv` keys.

`KEPLOY_DNS_MAX_SLOTS` and `KEPLOY_DNS_CREDIT_TTL_NS` are the names of
matching constants in `keploy/ebpf` headers. The Go code comments cite
them; this process does not read them from the environment.

## Test harness, not product knobs

Read by tests, or by a helper a test starts. A user run does not set
them, and setting them does not configure record or replay.

| Variable | Where |
|---|---|
| `KEPLOY_E2E_CRASH` | `cli/forced_crash_e2e.go`. Names a command path to crash, for an end-to-end test. |
| `KEPLOY_TEST_LIFELINE` | `internal/testproc/lifeline_linux.go`. |
| `KEPLOY_TEST_CPU_HOLD` | `internal/starvetest`. `1` marks a host where CPU-hold tests may run. |
| `KEPLOY_TEST_OWNER` | `internal/starvetest`. |
| `KEPLOY_BPF_GRACE_TEST_TAG` | `pkg/agent/bpfsafety`. Tags a grace-period test. |
| `KEPLOY_LEARN_LAZY_EVERY_RAW`, `KEPLOY_LEARN_SET_EVERY_CACHE` | Read by the learn package's tests (`== "1"`). A user run does not consult them. |

Other `KEPLOY_TEST_*`, `KEPLOY_ROW_*`, and `KEPLOY_*_REQUIRED` names live
in `_test.go` files only. They are harness switches for one test
binary, not settings of the keploy CLI.
