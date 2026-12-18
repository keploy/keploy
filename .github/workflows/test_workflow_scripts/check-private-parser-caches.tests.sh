#!/usr/bin/env bash
# check-private-parser-caches.tests.sh: exercises check-private-parser-caches.sh
# against the real repository and synthetic mutant repositories covering every
# private-module cache poisoning vector and golangci-lint single-source drift.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(git -C "$here" rev-parse --show-toplevel)"
check="$here/check-private-parser-caches.sh"

work="$(mktemp -d "${TMPDIR:-/tmp}/check-private-parser-caches.XXXXXX")"
trap 'rm -rf "$work"' EXIT

failures=0
cases=0

make_repo() {
  local dir="$work/$1"
  mkdir -p "$dir/.github/actions/setup-private-parsers" "$dir/.github/workflows/test_workflow_scripts"
  cp "$root/.github/actions/setup-private-parsers/action.yaml" "$dir/.github/actions/setup-private-parsers/action.yaml"
  cp "$root/.github/workflows/golangci-lint.yml" "$dir/.github/workflows/golangci-lint.yml"
  cp "$root/.github/workflows/integrations-tests.yml" "$dir/.github/workflows/integrations-tests.yml"
  cp "$root/.github/workflows/prepare_and_run.yml" "$dir/.github/workflows/prepare_and_run.yml"
  cp "$root/.github/workflows/release.yml" "$dir/.github/workflows/release.yml"
  cp "$root/.github/workflows/release-linux-static.yml" "$dir/.github/workflows/release-linux-static.yml"
  cp "$check" "$dir/.github/workflows/test_workflow_scripts/check-private-parser-caches.sh"
  git -C "$dir" init -q
  git -C "$dir" add -A
  echo "$dir"
}

replace_once() {
  python3 - "$1" "$2" "$3" <<'PY'
import sys
path, old, new = sys.argv[1], sys.argv[2], sys.argv[3]
s = open(path, "r", encoding="utf-8").read()
c = s.count(old)
assert c == 1, f"{path}: expected 1 occurrence of {old!r}, got {c}"
open(path, "w", encoding="utf-8").write(s.replace(old, new, 1))
PY
}

run_case() {
  local name="$1" dir="$2" want_rc="$3" want_sub="${4:-}"
  cases=$((cases + 1))
  local out rc=0
  out="$(cd "$dir" && bash .github/workflows/test_workflow_scripts/check-private-parser-caches.sh 2>&1)" || rc=$?
  if [ "$rc" -ne "$want_rc" ]; then
    echo "FAIL - $name: exit $rc, want $want_rc"
    printf '%s\n' "$out"
    failures=$((failures + 1))
    return
  fi
  if [ -n "$want_sub" ] && ! printf '%s\n' "$out" | grep -qF "$want_sub"; then
    echo "FAIL - $name: missing expected substring '$want_sub'"
    printf '%s\n' "$out"
    failures=$((failures + 1))
    return
  fi
  echo "ok   - $name"
}

# 1. Real repository passes clean.
run_case "clean repo passes" "$root" 0 "private-parser cache check: ok"

# 2. setup-private-parsers re-enables setup-go cache: ${{ inputs.go-cache }} (original bug).
d="$(make_repo mut-spp-cache-expr)"
replace_once "$d/.github/actions/setup-private-parsers/action.yaml" \
  $'        cache: false\n' \
  $'        cache: ${{ inputs.go-cache }}\n'
run_case "rejects setup-go cache expression in setup-private-parsers" "$d" 1 "cache: false"

# 3. setup-private-parsers omits cache: on setup-go (defaults to true in v6).
d="$(make_repo mut-spp-cache-omitted)"
replace_once "$d/.github/actions/setup-private-parsers/action.yaml" \
  $'        cache: false\n' \
  ""
run_case "rejects omitted setup-go cache in setup-private-parsers" "$d" 1 "cache: false"

# 4. setup-private-parsers uses actions/cache@v4 instead of read-only restore.
d="$(make_repo mut-spp-cache-save)"
replace_once "$d/.github/actions/setup-private-parsers/action.yaml" \
  "actions/cache/restore@v4" \
  "actions/cache@v4"
run_case "rejects actions/cache@v4 write inside setup-private-parsers" "$d" 1 "must not save caches"

# 5. golangci-lint.yml drops skip-save-cache on golangci-lint-action.
d="$(make_repo mut-gl-no-skip-save)"
replace_once "$d/.github/workflows/golangci-lint.yml" \
  $'          skip-save-cache: ${{ steps.private_parsers.outputs.enabled == \'true\' }}\n' \
  ""
run_case "rejects golangci-lint-action saving cache on private-parser runs" "$d" 1 "must disable cache saving"

# 6. golangci-lint.yml reintroduces dead master push branch.
d="$(make_repo mut-gl-master)"
replace_once "$d/.github/workflows/golangci-lint.yml" \
  $'    branches:\n      - main\n' \
  $'    branches:\n      - master\n      - main\n'
run_case "rejects dead master branch in golangci-lint.yml" "$d" 1 "dead branch 'master'"

# 7. golangci-lint.yml duplicates head.repo.fork condition instead of single-source output.
d="$(make_repo mut-gl-drift)"
replace_once "$d/.github/workflows/golangci-lint.yml" \
  $'      - name: Configure Git to use SSH\n        if: ${{ steps.private_parsers.outputs.enabled == \'true\' }}' \
  $'      - name: Configure Git to use SSH\n        if: ${{ github.event_name == \'pull_request\' && !github.event.pull_request.head.repo.fork }}'
run_case "rejects duplicated head.repo.fork condition in golangci-lint.yml" "$d" 1 "duplicates head.repo.fork"

# 8. golangci-lint.yml enables setup-go cache: true unconditionally.
d="$(make_repo mut-gl-setupgo-true)"
replace_once "$d/.github/workflows/golangci-lint.yml" \
  $'cache: ${{ steps.private_parsers.outputs.enabled != \'true\' }}' \
  "cache: true"
run_case "rejects unconditional setup-go cache: true in golangci-lint.yml" "$d" 1 "cache: false"

# 9. integrations-tests.yml drops pre-save private-module guard before Save the Go module cache.
d="$(make_repo mut-it-no-guard)"
python3 - "$d/.github/workflows/integrations-tests.yml" <<'PY'
import sys
p = sys.argv[1]
s = open(p, "r", encoding="utf-8").read()
i1 = s.index("      - name: Verify Go module cache contains no private modules")
i2 = s.index("      - name: Save the Go module cache")
open(p, "w", encoding="utf-8").write(s[:i1] + s[i2:])
PY
run_case "rejects Go module cache save in integrations-tests.yml without pre-save purge check" "$d" 1 "without an immediately preceding fail-closed purge/check step"

# 10. New workflow fetches keploy/integrations and uses default setup-go (cache omitted -> defaults true).
d="$(make_repo mut-new-wf-default-cache)"
cat > "$d/.github/workflows/bad-private.yml" <<'YAML'
name: bad-private
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
      - name: Add Private Parsers
        uses: ./.github/actions/setup-private-parsers
        with:
          ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
git -C "$d" add .github/workflows/bad-private.yml
run_case "rejects new workflow with setup-private-parsers and default setup-go cache" "$d" 1 "bad-private.yml"

# 11. Flow-style setup-go with `{ cache: true }` inside a private-parser job is caught.
d="$(make_repo mut-flow-style)"
cat > "$d/.github/workflows/bad-flow.yml" <<'YAML'
name: bad-flow
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@v6
        with: { go-version-file: go.mod, cache: true }
      - uses: ./.github/actions/setup-private-parsers
        with:
          ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
git -C "$d" add .github/workflows/bad-flow.yml
run_case "rejects flow-style setup-go cache: true in private-parser job" "$d" 1 "bad-flow.yml"

if [ "$failures" -gt 0 ]; then
  echo "check-private-parser-caches tests: $failures of $cases failed" >&2
  exit 1
fi
echo "check-private-parser-caches tests: all $cases cases pass"
