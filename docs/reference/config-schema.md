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

Every object in the schema forbids additional properties, so a
misspelled or renamed key is flagged before Keploy ever runs.

## Validate in CI

```bash
keploy config validate            # ./keploy.yml (or keploy.yaml)
keploy config validate ./svc      # a directory holding the config
keploy config validate path/to/keploy.yml
keploy config validate --config-path ./svc
```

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

Never hand-edit the schema. After changing `config.Config`:

```bash
keploy config schema > config/keploy.schema.json
```

`TestCommittedSchemaMatchesGenerator` (in `config/schema_test.go`)
fails CI until the committed copy is regenerated.
