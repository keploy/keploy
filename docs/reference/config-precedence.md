# Configuration precedence

Most settings resolve through the same layers, highest first.
This is the order `PreProcessFlags` (`cli/provider/cmd.go`) binds
viper in, with the tests that pin it:
`cli/provider/config_precedence_test.go` (the layering itself) and
`pkg/strictwindow_env_test.go` (the strict-window fold). The
exceptions are collected under "Exceptions and wrinkles" below —
read the table as normal Viper resolution, then the exceptions.

| #   | Layer                                      | Notes                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| --- | ------------------------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 1   | CLI flag                                   | e.g. `--app-name`, `--config-path`. A given flag beats every layer below.                                                                                                                                                                                                                                                                                                                                                                           |
| 2   | Environment variable                       | Two mechanisms. Automatic: viper's `KEPLOY` prefix for top-level keys (`appName` → `KEPLOY_APPNAME`). Explicit: `utils.BindFlagsToViper` binds every flag to a `<command>.<camelFlag>` key **and** an env var named `<COMMAND>_<FLAG>` upper-cased — so flag-backed nested settings answer to e.g. `TEST_DELAY` (for `test.delay` via `--delay`) with no `KEPLOY_` prefix and no key replacer. Nested settings without a flag have no env spelling. |
| 3   | `<app-dir>/<dir-name>.keploy.yml` override | Merged over the base file (same config layer, later merge wins). The file name derives from the application folder's name. **Requires the base file (row 4) to exist** — override loading sits inside the base-file branch of `PreProcessFlags`, so the override alone cannot configure a project.                                                                                                                                                  |
| 4   | `keploy.yml` / `keploy.yaml`               | Read from `--config-path` (a directory) or the working directory. Only those two spellings count as the config file.                                                                                                                                                                                                                                                                                                                                |
| 5   | Built-in defaults                          | `config/default.go`.                                                                                                                                                                                                                                                                                                                                                                                                                                |

## Exceptions and wrinkles

**Blank means unset (for `appName`).** A blank `--app-name` or
`KEPLOY_APPNAME=` is dropped before the layers above resolve, so
the file's `appName` (else the git repository, else the folder
name) names the run. A blank value is not a choice to override
with emptiness.

**Record-buffer knobs resolve env-after-flag.** The
`record.recordBuffer.*` tuning settings (`--queue-size`,
`--max-memory-per-conn`, the consumer stall grace) are applied in
`ValidateFlags` by the `resolveRecordBuffer*` helpers
(`cli/provider/cmd.go`): the flag is applied first, then a set
`KEPLOY_RECORD_*` env var (`KEPLOY_RECORD_QUEUE_SIZE`,
`KEPLOY_RECORD_MAX_MEMORY_PER_CONN`,
`KEPLOY_RECORD_CONSUMER_STALL_GRACE`) overwrites it — for these
settings the env beats the flag, inverting layers 1–2. A
malformed env value is ignored (debug-logged), keeping the
flag/file value instead of failing the command.

**`KEPLOY_STRICT_MOCK_WINDOW` folds in after resolution.** Strict
mock-window containment is not a normal layered setting: the
per-call decision (already resolved — flag/file/default — and
carried in `MockFilterParams.StrictMockWindow`) is folded with
the process env by `pkg.IsStrictMockWindow` (`pkg/util.go`):

| Env value                               | Effect                                                                                                                   |
| --------------------------------------- | ------------------------------------------------------------------------------------------------------------------------ |
| `0` / `false` / `no` / `off` (any case) | Strict **off**, unconditionally — beats flag and file. The escape hatch for recordings that predate mock classification. |
| `1` / `true` / `yes` / `on` (any case)  | Strict **on** (OR-ed into the resolved decision).                                                                        |
| unset / anything else                   | No override; the resolved decision stands.                                                                               |

The env is parsed **once at process start**; changing it
mid-process has no effect (in-process tests swap the parsed vars
instead). Changing it between processes is the supported use.

## Build-tag caveat

The `viper_bind_struct` build tag is load-bearing: without it,
viper does not bind config fields to the struct and values
silently fall back to defaults (see `AGENTS.md`). Release and CI
builds carry the tag (`go build -tags=viper_bind_struct`); a
hand-built binary without it will not honor the table above.
