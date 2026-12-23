# Exit codes

**Audience**: anyone scripting Keploy in CI, and authors of wrappers
(VS Code extension, hosted runners) that react to how a run ended.

Keploy's own codes stay below 10 so they never collide with the
enterprise build's `keploy ui` range (10–125) or the shell's reserved
126/127. The single source of truth in code is `utils/exitcodes.go`;
`TestExitCodesDocumented` in that package fails if this table and the
constants drift apart.

| Code | Meaning |
|---|---|
| 0 | Success: the run (and the wrapped test command, if any) succeeded. |
| 1 | Generic Keploy-side failure: Keploy ran and failed without a more specific code below. |
| 3 | Privileges required: Keploy could not obtain the kernel privileges eBPF needs (`CAP_SYS_ADMIN` / `CAP_BPF` / `CAP_NET_ADMIN` / `CAP_PERFMON`). Remedy: `setcap` the binary once, or run elevated. Retrying unprivileged will not help. |
| 4 | Unsupported platform: the requested mode cannot work on this OS/arch at all (for example a native command where only the container path is supported). Change the command shape; do not retry. |
| 6 | Environment unsupported: Keploy had the privileges it asked for, but the machine or container lacks something instrumentation needs (tracefs/debugfs not mounted, or a Docker-mode agent with no non-loopback IPv4 address). Change the environment, not the privileges. |
| 8 | Usage error: the command line itself was wrong — unknown command or verb, unparseable flag, wrong argument count. The command never ran. CI can tell a mistyped invocation apart from a real failure (1) by this code. |
| `<runner>` | The wrapped command's **own** exit code, propagated verbatim: the test command under `keploy mock`, and the app `keploy record` runs when it exits while being recorded. See the exceptions below. |
| `128+N` | The run was stopped by signal N before it had a verdict (SIGINT 130, SIGHUP 129, SIGTERM 143): `keploy mock replay`, and `keploy test` under `KEPLOY_PROVEN=1`. Without the proven switch, a stopped `keploy test` exits 0 unless what it reached already fails it. |

## Propagated runner codes and their exceptions

A wrapped command's own `1`, `3`, `4`, `5`, `6`, or `8` reads exactly
like Keploy's codes above. That collision is the price of passing the
code through untouched, and every CI job depends on the passthrough —
Keploy never overwrites the runner's code once it is known. Three
`keploy record` exceptions apply:

- An app stopped by SIGTERM/SIGINT (143/130) ends the record run
  normally, with exit 0.
- Under `docker compose`, a run ended by the Keploy agent's own crash
  is Keploy's failure (1), not the app's end.
- Under `docker compose`, a project that stopped before the app ever
  started fails with 1 even though compose itself reported 0.

## Codes Keploy does not assign

- **2** is Go's own runtime exit for an unrecovered panic or fatal
  error. Keploy deliberately does not use it, so a Keploy-originated
  2 always means "crashed", never "usage error". A wrapped command
  that exits 2 itself still propagates verbatim, so runner code 2
  remains ambiguous between the two.
- **5** belongs to the enterprise build (a command that needs a
  session it cannot use). This build never exits 5 itself — but a
  wrapped runner may, and it propagates verbatim per the `<runner>`
  row above.

## Choosing what to branch on

For commands that cannot propagate a runner code, branch on
`3`/`4`/`6`/`8` to show setup or invocation help — Keploy-originated
codes there are never the tests' fault — and on `1` for "Keploy ran
and failed", then read the run's report
(`keploy/reports/test-run-*/`) to tell a failing suite from an
infrastructure failure.

Two read-only inspection commands follow the same rule without
propagating any runner code: `keploy validate` exits `1` when any
error-severity finding exists and `0` otherwise (warnings never
fail it), and `keploy doctor` exits `1` only when a required check
fails.

For wrapped commands (`keploy record`, `keploy test`,
`keploy mock`), the exit code alone cannot distinguish the two
sources: a wrapped command exiting `3`, `4`, `6`, `8`, or `1` itself
propagates verbatim and reads exactly like Keploy's own code.
Anything else non-zero is likewise the wrapped command's own code
(or a signal stop, `128+N`) — report it as the command's result, not
as a Keploy failure, and use the run's report or logs to tell a
runner failure from a Keploy failure when it matters.
