# CLI surface that `--help` does not spell out

`keploy --help` lists every command. This page is the behaviour that
the one-line flag text leaves out. Environment variables are in
[env-vars.md](env-vars.md).

## `keploy diff <run1> <run2>`

Compares two finished test runs and prints regressions and fixes
(`cli/diff.go`, `pkg/service/diff`).

```bash
keploy diff test-run-1 test-run-2 -t "test-set-1,test-set-2"
```

The two run IDs are positional arguments, or `--run1` and `--run2`.
Both are required. `-t` / `--test-sets` limits the comparison to those
sets. More than two positional arguments is a usage error.

## `keploy test --must-pass`

Requires `--test-sets`. Without it keploy refuses to start, with
`--test-sets flag must be set to use --must-pass=true`. The flag exists
so a must-pass run cannot delete failing cases from every set in the
project when the failure came from an application change rather than
flakiness (`cli/provider/cmd.go`).

When it is on:

- A test set that still fails after the allowed attempts has its
  failing cases removed.
- Coverage is skipped for that run.
- `--flaky-check-retry` defaults to 3 when the flag was not passed
  (its ordinary default is 1).
- `--max-fail-attempts` cannot be 0. The flag default is 5: the number
  of test-set failures must-pass mode will still allow.

## `keploy test --assert-dependencies`

Default **false**, on purpose. A test whose recorded response still
matches, but whose recorded per-test dependency was not observed in
that test's window, passes today. Turning the default on would fail
existing suites on upgrade.

With the flag, that case is a failed test: `FAILED` status, a failed
test set, and a non-zero exit. It is not the same as
`--strict-failure`, which only promotes a test whose response also
failed.

Only per-test-tier mocks are eligible. DNS is excluded. Under the
default lax classification, no tag value makes an HTTP, HTTP2,
Postgres, PostgresV2, MySQL, or Generic mock per-test: an untagged
mock is session-tier, and a non-canonical tag such as `mocks` is too
(`DeriveLifetime` rules 4 and 5 in `pkg/models/lifetime.go`). Setting
`KEPLOY_STRICT_MOCK_WINDOW` to `1`, `true`, `yes`, or `on` at process
start turns off only the second half: a non-canonical, non-empty tag
is then kept per-test. A mock with no type tag at all stays
session-tier either way, so strict-window mode alone does not make it
checkable. `test.strictMockWindow: true` turns off neither half at
disk-load time. A mock whose HTTP, HTTP/2, or MySQL recorder stated a
lifetime is kept as stated, including a stated per-test lifetime, and
that mock can be checked. A metadata tag alone does not. The Generic
recorder states a per-test lifetime for later exchanges too, but
serving does not read it: Generic keeps its `type=config` session
classification, so a stated per-test Generic mock is not checkable
this way either. Mongo, Redis, and the other gRPC-style kinds are
outside that fallback, so their per-test mocks can be checked too.

Set-wide, it does not run for `--base-path`, for `--disable-mapping`,
or for a test set with no usable `mappings.yaml`. Every test in that
set then reports `dependencies_checked=false` (not checked, not clean).
Keploy logs one warning per test set naming that reason.

A streaming test case is exempt on its own. An ordinary test in the
same set is still checked when it is eligible. A failed consumed-mock
fetch, a test the mapping records no dependency for, and a test whose
mapped dependencies are all ineligible are unchecked one test at a
time. The full contract is the `assertDependencies` comment on
`config.Test` in `config/config.go`. The same field in `keploy.yml`
is `test.assertDependencies`.

## Not a command

`keploy gen` is not registered. Do not document it as something a
user can run.
