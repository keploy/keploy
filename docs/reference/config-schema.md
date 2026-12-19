# keploy.yml JSON Schema & validation

`config/keploy.schema.json` is a JSON Schema (draft 2020-12) for
`keploy.yml`, generated from the `config.Config` struct's YAML tags
by `config.GenerateSchema`. A test fails if the committed schema
drifts from the struct, so the file always matches the binary
that ships with it.

## Use it in your editor

```bash
keploy config schema > keploy.schema.json
```

Then point your YAML language server at it, e.g. VS Code
(`redhat.vscode-yaml`):

```json
"yaml.schemas": { "./keploy.schema.json": "keploy.yml" }
```

Objects generated from structs forbid additional properties, so a
misspelled or renamed key is flagged before Keploy ever runs.
Maps with user-defined keys (`test.selectedTests`, port
replacements) instead allow any key and validate the values —
including numeric-key constraints where the destination type
requires them.

## Validate in CI

```bash
keploy config validate            # ./keploy.yml (or keploy.yaml)
keploy config validate ./svc      # a directory holding the config
keploy config validate path/to/keploy.yml
keploy config validate --config-path ./svc
```

With no argument (or a directory), `keploy.yaml` takes precedence
over `keploy.yml` when both exist — the runtime loader's lookup
order. Pass the file explicitly to check the other one.

Exit 0 prints `valid: <file>`; unknown keys and type mismatches
exit non-zero with their YAML paths, e.g.:

```
Error: invalid ./keploy.yml:
  - at '/test/delay': got string, want integer
  - at '': additional properties 'bogusKey' not allowed
```

Static check only: the runtime loader tolerates unknown keys, so
`validate` is stricter than loading — that strictness is the
point, and a file that passes `validate` still loads exactly as
before.

## Regenerating

Never hand-edit the schema. After changing `config.Config`,
regenerate with a binary built from the changed checkout (the
`keploy` on your PATH may predate the struct change, and a shell
redirect would truncate the tracked file before running):

```bash
tmp=$(mktemp -d) && go build -tags=viper_bind_struct -o $tmp/keploy . && $tmp/keploy config schema > $tmp/schema.json && mv $tmp/schema.json config/keploy.schema.json
```

`TestCommittedSchemaMatchesGenerator` (in `config/schema_test.go`)
fails CI until the committed copy is regenerated.
