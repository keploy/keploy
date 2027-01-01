#!/usr/bin/env bash
# check-private-parser-caches.tests.sh: exercises check-private-parser-caches.sh
# against the real repository and synthetic mutant/bypass repositories covering
# every private-module cache poisoning vector:
#   - local & nested composites, missing/non-composite local actions
#   - reusable workflows (caller->callee private taint, secrets: inherit,
#     missing callee, remote reusable workflow in a private job)
#   - whole-job private detection (workflow env, job env, strategy/matrix,
#     dynamic secrets[...], toJSON(secrets), SSH git clone)
#   - strict positive action allowlist (rejects forks like keploy/setup-go,
#     remote composites, docker/build-push-action, actions/cache post-save,
#     runs-on/cache, parent cache paths)
#   - cache-dir redirection via env, GITHUB_ENV, GITHUB_PATH, go env -w, and
#     ZIG_GLOBAL_CACHE_DIR into .zig
#   - shared self-hosted runner tainting (Windows self-hosted runner)
#   - verify_modcache & verify_zig_cache immediate ordering, if: bypasses, and
#     live behavioral tests (read-only modcache, case-insensitive SSH vcs.info,
#     fatal find error, GOCACHE redirect, and hashed build-cache content scan).
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(git -C "$here" rev-parse --show-toplevel)"

work="$(mktemp -d "${TMPDIR:-/tmp}/check-private-parser-caches.XXXXXX")"
cleanup() {
  chmod -R u+w "$work" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

failures=0
cases=0

# Stage a template repo once with all tracked .github workflows/actions so each
# synthetic test repo has valid reusable-workflow and composite references.
tpl="$work/_template"
mkdir -p "$tpl/.github"
cp -R "$root/.github/actions" "$tpl/.github/actions"
cp -R "$root/.github/workflows" "$tpl/.github/workflows"
git -C "$tpl" init -q
git -C "$tpl" add -A

make_repo() {
  local dir="$work/$1"
  cp -R "$tpl" "$dir"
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

# 2. setup-private-parsers re-enables setup-go cache: ${{ inputs.go-cache }}.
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
run_case "rejects actions/cache@v4 write inside setup-private-parsers" "$d" 1 "not on the private-job allowlist"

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

# 9. Bypass: moving id: private_parsers AFTER actions/setup-go@v6 in golangci-lint.yml.
d="$(make_repo mut-gl-toggle-after-setupgo)"
python3 - "$d/.github/workflows/golangci-lint.yml" <<'PY'
import sys
p = sys.argv[1]
s = open(p, "r", encoding="utf-8").read()
t_start = s.index("      - name: Determine whether to load private parsers\n")
g_start = s.index("      - uses: actions/setup-go@v6\n")
c_start = s.index("      - name: Check for direct import of keploy/integrations\n")
toggle_blk = s[t_start:g_start]
go_blk = s[g_start:c_start]
open(p, "w", encoding="utf-8").write(s[:t_start] + go_blk + toggle_blk + s[c_start:])
PY
run_case "rejects private_parsers toggle placed after actions/setup-go" "$d" 1 "cache: false"

# 10. Bypass: integrations-tests.yml adds ~/.cache/go-build to Save the Go module cache path.
d="$(make_repo mut-it-gocache-path)"
replace_once "$d/.github/workflows/integrations-tests.yml" \
  $'      - name: Save the Go module cache\n        if: ${{ !cancelled() && steps.cache.outcome == \'success\' && steps.cache.outputs.cache-hit != \'true\' && steps.verify_modcache.outcome == \'success\' && github.ref == \'refs/heads/main\' }}\n        uses: actions/cache/save@v4\n        with:\n          path: ~/go/pkg/mod\n' \
  $'      - name: Save the Go module cache\n        if: ${{ !cancelled() && steps.cache.outcome == \'success\' && steps.cache.outputs.cache-hit != \'true\' && steps.verify_modcache.outcome == \'success\' && github.ref == \'refs/heads/main\' }}\n        uses: actions/cache/save@v4\n        with:\n          path: |\n            ~/go/pkg/mod\n            ~/.cache/go-build\n'
run_case "rejects adding ~/.cache/go-build to integrations-tests save path" "$d" 1 "not allowlisted"

# 11. Bypass: integrations-tests.yml drops steps.verify_modcache.outcome == 'success' from save if:.
d="$(make_repo mut-it-save-ungated)"
replace_once "$d/.github/workflows/integrations-tests.yml" \
  " && steps.verify_modcache.outcome == 'success'" \
  ""
run_case "rejects integrations-tests save not gated on verify_modcache success" "$d" 1 "steps.verify_modcache.outcome == 'success'"

# 12. Bypass (R1-B7 + R1-B7expr): integrations-tests.yml disables verify_modcache via if: false or false && ...
d="$(make_repo mut-it-verify-false)"
replace_once "$d/.github/workflows/integrations-tests.yml" \
  $'        id: verify_modcache\n        if: ${{ !cancelled() && steps.cache.outcome == \'success\' && steps.cache.outputs.cache-hit != \'true\' && github.ref == \'refs/heads/main\' }}\n' \
  $'        id: verify_modcache\n        if: false\n'
run_case "rejects if: false on integrations-tests verify_modcache step" "$d" 1 "verify_modcache if:"

d="$(make_repo mut-it-verify-false-expr)"
replace_once "$d/.github/workflows/integrations-tests.yml" \
  $'        id: verify_modcache\n        if: ${{ !cancelled() && steps.cache.outcome == \'success\' && steps.cache.outputs.cache-hit != \'true\' && github.ref == \'refs/heads/main\' }}\n' \
  $'        id: verify_modcache\n        if: ${{ false && !cancelled() && steps.cache.outcome == \'success\' && steps.cache.outputs.cache-hit != \'true\' && github.ref == \'refs/heads/main\' }}\n'
run_case "rejects R1-B7expr false && ... on integrations-tests verify_modcache" "$d" 1 "verify_modcache if:"

# 13. Bypass (N6): OR disjunction weakening steps.verify_modcache.outcome == 'success'.
d="$(make_repo mut-it-n6-or-bypass)"
replace_once "$d/.github/workflows/integrations-tests.yml" \
  " && steps.verify_modcache.outcome == 'success'" \
  " && (steps.verify_modcache.outcome == 'success' || steps.verify_modcache.outcome == 'failure')"
run_case "rejects N6 OR disjunction bypassing verify_modcache outcome" "$d" 1 "unconditionally require steps.verify_modcache.outcome == 'success'"

# 14. Bypass (N10): verify_modcache moved above tests (not immediately before save).
d="$(make_repo mut-it-n10-verify-early)"
python3 - "$d/.github/workflows/integrations-tests.yml" <<'PY'
import sys
p = sys.argv[1]
s = open(p, "r", encoding="utf-8").read()
t_start = s.index("      - name: Run keploy's request-time row over the integrations parsers\n")
v_start = s.index("      - name: Verify Go module cache contains no private modules\n")
sv_start = s.index("      - name: Save the Go module cache\n")
test_blk = s[t_start:v_start]
verify_blk = s[v_start:sv_start]
open(p, "w", encoding="utf-8").write(s[:t_start] + verify_blk + test_blk + s[sv_start:])
PY
run_case "rejects N10 verify_modcache not immediately before Save the Go module cache" "$d" 1 "immediately before it"

# 15. Bypass: new local composite wrapping setup-go (default cache) + go get integrations.
d="$(make_repo mut-other-composite)"
mkdir -p "$d/.github/actions/custom-private-go"
cat > "$d/.github/actions/custom-private-go/action.yml" <<'YAML'
name: Custom Private Go
runs:
  using: composite
  steps:
    - uses: actions/setup-go@v6
      with:
        go-version-file: go.mod
    - shell: bash
      run: go get github.com/keploy/integrations@main
YAML
cat > "$d/.github/workflows/uses-custom-composite.yml" <<'YAML'
name: uses-custom-composite
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: ./.github/actions/custom-private-go
YAML
git -C "$d" add .github/actions/custom-private-go/action.yml .github/workflows/uses-custom-composite.yml
run_case "rejects other local composite wrapping setup-go + private integrations fetch" "$d" 1 "custom-private-go/action.yml"

# 16. Bypass: private job caches ~/Library/Caches (macOS GOCACHE parent directory).
d="$(make_repo mut-macos-parent-cache)"
cat > "$d/.github/workflows/bad-macos-cache.yml" <<'YAML'
name: bad-macos-cache
on: [push]
jobs:
  build:
    runs-on: macos-latest
    steps:
      - uses: ./.github/actions/setup-private-parsers
        with:
          ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
      - uses: actions/cache@v4
        with:
          path: ~/Library/Caches
          key: macos-caches
YAML
git -C "$d" add .github/workflows/bad-macos-cache.yml
run_case "rejects ~/Library/Caches parent path via actions/cache in private job" "$d" 1 "not on the private-job allowlist"

# 17. Bypass: another workflow copies fake private_parsers toggle while running setup-private-parsers.
d="$(make_repo mut-fake-toggle)"
cat > "$d/.github/workflows/fake-toggle.yml" <<'YAML'
name: fake-toggle
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - id: private_parsers
        run: echo "enabled=false" >> "$GITHUB_OUTPUT"
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
          cache: ${{ steps.private_parsers.outputs.enabled != 'true' }}
      - uses: ./.github/actions/setup-private-parsers
        with:
          ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
git -C "$d" add .github/workflows/fake-toggle.yml
run_case "rejects fake private_parsers toggle in another workflow" "$d" 1 "fake-toggle.yml"

# 18. Bypass: third-party cache action (runs-on/cache@v4) in a private job.
d="$(make_repo mut-third-party-cache)"
cat > "$d/.github/workflows/bad-third-party-cache.yml" <<'YAML'
name: bad-third-party-cache
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: ./.github/actions/setup-private-parsers
        with:
          ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
      - uses: runs-on/cache@v4
        with:
          path: ~/go/pkg/mod
          key: custom-mod
YAML
git -C "$d" add .github/workflows/bad-third-party-cache.yml
run_case "rejects third-party cache action (runs-on/cache@v4) in private job" "$d" 1 "not on the private-job allowlist"

# 19. Bypass (M3): job-level env secret ONLY (no integrations string in any step!).
d="$(make_repo mut-job-env-only)"
cat > "$d/.github/workflows/bad-job-env-only.yml" <<'YAML'
name: bad-job-env-only
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    env:
      DEPLOY_KEY: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
    steps:
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
      - run: ./scripts/fetch-private.sh
YAML
git -C "$d" add .github/workflows/bad-job-env-only.yml
run_case "rejects job-level env secret with no step string (kills M3)" "$d" 1 "bad-job-env-only.yml"

# 20. Bypass (M8): workflow-level env secret ONLY (no integrations string in job or steps!).
d="$(make_repo mut-wf-env-only)"
cat > "$d/.github/workflows/bad-wf-env-only.yml" <<'YAML'
name: bad-wf-env-only
on: [push]
env:
  DEPLOY_KEY: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
      - run: ./scripts/fetch-private.sh
YAML
git -C "$d" add .github/workflows/bad-wf-env-only.yml
run_case "rejects workflow-level env secret with no job/step string (kills M8)" "$d" 1 "bad-wf-env-only.yml"

# 21. Bypass: flow-style setup-go `{ cache: true }` inside a private job.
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

# 22. Bypass (N1 + N1c): reusable workflow callee receiving deploy key/repo via with: + secrets:.
d="$(make_repo mut-n1-reusable-callee)"
cat > "$d/.github/workflows/rv-n1-callee.yml" <<'YAML'
name: rv-n1-callee
on:
  workflow_call:
    inputs:
      parsers_repo:
        type: string
        required: true
    secrets:
      parsers_key:
        required: true
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
      - uses: actions/checkout@v4
        with:
          repository: ${{ inputs.parsers_repo }}
          ssh-key: ${{ secrets.parsers_key }}
YAML
cat > "$d/.github/workflows/rv-n1-caller.yml" <<'YAML'
name: rv-n1-caller
on: [push]
jobs:
  call:
    uses: ./.github/workflows/rv-n1-callee.yml
    with:
      parsers_repo: keploy/integrations
    secrets:
      parsers_key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
git -C "$d" add .github/workflows/rv-n1-callee.yml .github/workflows/rv-n1-caller.yml
run_case "rejects N1 reusable workflow callee with default setup-go cache" "$d" 1 "rv-n1-callee.yml"

d="$(make_repo mut-n1c-reusable-goget)"
cat > "$d/.github/workflows/rv-n1c-callee.yml" <<'YAML'
name: rv-n1c-callee
on:
  workflow_call:
    inputs:
      extra_module:
        type: string
        required: true
    secrets:
      deploy_key:
        required: true
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
      - env:
          MOD: ${{ inputs.extra_module }}
        run: go get "$MOD@main"
YAML
cat > "$d/.github/workflows/rv-n1c-caller.yml" <<'YAML'
name: rv-n1c-caller
on: [push]
jobs:
  call:
    uses: ./.github/workflows/rv-n1c-callee.yml
    with:
      extra_module: github.com/keploy/integrations
    secrets:
      deploy_key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
git -C "$d" add .github/workflows/rv-n1c-callee.yml .github/workflows/rv-n1c-caller.yml
run_case "rejects N1c reusable workflow callee running go get with default setup-go" "$d" 1 "rv-n1c-callee.yml"

# 23. Bypass: secrets: inherit + missing local callee + remote reusable workflow.
d="$(make_repo mut-n1-inherit-missing-remote)"
cat > "$d/.github/workflows/rv-missing-callee.yml" <<'YAML'
name: rv-missing-callee
on: [push]
jobs:
  call_missing:
    uses: ./.github/workflows/does-not-exist.yml
    secrets: inherit
  call_remote:
    uses: keploy/ci-shared/.github/workflows/build.yml@main
    secrets:
      key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
git -C "$d" add .github/workflows/rv-missing-callee.yml
run_case "rejects missing local reusable callee and remote reusable workflow" "$d" 1 "not found or unreadable"

# 24. Bypass (N2): strategy.matrix + dynamic secrets[matrix.key] and toJSON(secrets).
d="$(make_repo mut-n2-matrix-secret)"
cat > "$d/.github/workflows/rv-n2-matrix.yml" <<'YAML'
name: rv-n2-matrix
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        include:
          - repo: keploy/integrations
            key: INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE
    steps:
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
      - uses: actions/checkout@v4
        with:
          repository: ${{ matrix.repo }}
          ssh-key: ${{ secrets[matrix.key] }}
YAML
git -C "$d" add .github/workflows/rv-n2-matrix.yml
run_case "rejects N2 matrix-carried secret + dynamic secrets[...]" "$d" 1 "rv-n2-matrix.yml"

d="$(make_repo mut-n2-tojson)"
cat > "$d/.github/workflows/rv-n2-tojson.yml" <<'YAML'
name: rv-n2-tojson
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
      - env:
          ALL_SECRETS: ${{ toJSON(secrets) }}
        run: echo "ok"
YAML
git -C "$d" add .github/workflows/rv-n2-tojson.yml
run_case "rejects dynamic toJSON(secrets) with default setup-go cache" "$d" 1 "rv-n2-tojson.yml"

# 25. Bypass (N4c): forked/mirrored setup-go action (keploy/setup-go@v6).
d="$(make_repo mut-n4c-fork-setupgo)"
cat > "$d/.github/workflows/rv-n4c-fork.yml" <<'YAML'
name: rv-n4c-fork
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: keploy/setup-go@v6
        with:
          go-version-file: go.mod
      - uses: ./.github/actions/setup-private-parsers
        with:
          ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
git -C "$d" add .github/workflows/rv-n4c-fork.yml
run_case "rejects N4c forked keploy/setup-go@v6 in private job" "$d" 1 "not on the private-job allowlist"

# 26. Bypass (N7): remote composite action in a private job.
d="$(make_repo mut-n7-remote-composite)"
cat > "$d/.github/workflows/rv-n7-remote.yml" <<'YAML'
name: rv-n7-remote
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: keploy/ci-actions/setup-go-warm@v1
      - uses: ./.github/actions/setup-private-parsers
        with:
          ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
git -C "$d" add .github/workflows/rv-n7-remote.yml
run_case "rejects N7 remote composite in private job" "$d" 1 "not on the private-job allowlist"

# 27. Bypass (N8): docker/build-push-action with cache-to via env in private job.
d="$(make_repo mut-n8-docker-gha)"
cat > "$d/.github/workflows/rv-n8-docker.yml" <<'YAML'
name: rv-n8-docker
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    env:
      CACHE_TO: type=gha,mode=max
    steps:
      - uses: ./.github/actions/setup-private-parsers
        with:
          ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
      - uses: docker/build-push-action@v6
        with:
          cache-to: ${{ env.CACHE_TO }}
YAML
git -C "$d" add .github/workflows/rv-n8-docker.yml
run_case "rejects N8 docker/build-push-action in private job" "$d" 1 "not on the private-job allowlist"

# 28. Bypass (N3a, N3b, N3c, N3d): cache-dir redirection via GITHUB_ENV, job env, ZIG_GLOBAL_CACHE_DIR.
d="$(make_repo mut-n3a-zig-gomodcache)"
replace_once "$d/.github/workflows/release-linux-static.yml" \
  $'          echo "ZIG_GLOBAL_CACHE_DIR=$RUNNER_TEMP/zig-cache" >> "$GITHUB_ENV"\n' \
  $'          echo "ZIG_GLOBAL_CACHE_DIR=$RUNNER_TEMP/zig-cache" >> "$GITHUB_ENV"\n          echo "GOMODCACHE=$GITHUB_WORKSPACE/.zig/gomod" >> "$GITHUB_ENV"\n'
run_case "rejects N3a GOMODCACHE redirect via GITHUB_ENV in release-linux-static.yml" "$d" 1 "GOMODCACHE"

d="$(make_repo mut-n3b-it-gocache)"
replace_once "$d/.github/workflows/integrations-tests.yml" \
  $'        run: bash keploy/.github/workflows/test_workflow_scripts/integrations-tests.sh test keploy integrations\n' \
  $'        run: |\n          echo "GOCACHE=$HOME/go/pkg/mod/cache/gobuild" >> "$GITHUB_ENV"\n          bash keploy/.github/workflows/test_workflow_scripts/integrations-tests.sh test keploy integrations\n'
run_case "rejects N3b GOCACHE redirect via GITHUB_ENV in integrations-tests.yml" "$d" 1 "GOCACHE"

d="$(make_repo mut-n3c-job-env-gomodcache)"
replace_once "$d/.github/workflows/release-linux-static.yml" \
  $'    runs-on: ${{ matrix.runner }}\n' \
  $'    runs-on: ${{ matrix.runner }}\n    env:\n      GOMODCACHE: ${{ github.workspace }}/.zig/gomod\n'
run_case "rejects N3c job env GOMODCACHE redirect in release-linux-static.yml" "$d" 1 "GOMODCACHE"

d="$(make_repo mut-n3d-zig-global-cache)"
# shellcheck disable=SC2016
replace_once "$d/.github/workflows/release-linux-static.yml" \
  'ZIG_GLOBAL_CACHE_DIR=$RUNNER_TEMP/zig-cache' \
  'ZIG_GLOBAL_CACHE_DIR=$GITHUB_WORKSPACE/.zig/cache'
run_case "rejects N3d ZIG_GLOBAL_CACHE_DIR redirected into .zig" "$d" 1 "ZIG_GLOBAL_CACHE_DIR"

# 29. Bypass (N9): another job on the shared [self-hosted, Windows, X64] runner adds default setup-go.
d="$(make_repo mut-n9-selfhosted-win)"
replace_once "$d/.github/workflows/golang_docker_windows.yml" \
  $'      - name: Checkout repository\n        uses: actions/checkout@v4\n        with:\n          clean: true\n' \
  $'      - name: Checkout repository\n        uses: actions/checkout@v4\n        with:\n          clean: true\n      - uses: actions/setup-go@v6\n        with:\n          go-version-file: go.mod\n'
run_case "rejects N9 default setup-go cache on shared self-hosted Windows runner" "$d" 1 "golang_docker_windows.yml"

# 30. Bypass: moving Save zig cache after Add Private Parsers in release-linux-static.yml.
d="$(make_repo mut-zig-save-after-private)"
python3 - "$d/.github/workflows/release-linux-static.yml" <<'PY'
import sys
p = sys.argv[1]
s = open(p, "r", encoding="utf-8").read()
z_start = s.index("      - name: Restore zig cache\n")
p_start = s.index("      - name: Add Private Parsers\n")
b_start = s.index("      - name: Build keploy the release way\n")
zig_blk = s[z_start:p_start]
priv_blk = s[p_start:b_start]
open(p, "w", encoding="utf-8").write(s[:z_start] + priv_blk + zig_blk + s[b_start:])
PY
run_case "rejects Save zig cache placed after setup-private-parsers" "$d" 1 "must run before private step"

# 30b. Bypass (R3-B2 X5): private checkout into .zig/zig/parsers placed before Save zig cache.
d="$(make_repo mut-r3-b2-x5-zig-private-checkout)"
replace_once "$d/.github/workflows/release-linux-static.yml" \
  $'      - name: Verify zig cache contains only zig toolchain\n' \
  $'      - name: Sneak private checkout into zig\n        uses: actions/checkout@v4\n        with:\n          repository: keploy/integrations\n          ssh-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}\n          path: .zig/zig/parsers\n      - name: Verify zig cache contains only zig toolchain\n'
run_case "rejects R3-B2 X5 private checkout before Save zig cache" "$d" 1 "must run before private step"

# 30c. Bypass (R3-B2 X5b): local composite wrapping setup-private-parsers before Save zig cache.
d="$(make_repo mut-r3-b2-x5b-zig-private-wrapper)"
mkdir -p "$d/.github/actions/wrap-priv"
cat > "$d/.github/actions/wrap-priv/action.yml" <<'YAML'
name: wrap-priv
runs:
  using: composite
  steps:
    - uses: ./.github/actions/setup-private-parsers
      with:
        ssh-private-key: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}
YAML
replace_once "$d/.github/workflows/release-linux-static.yml" \
  $'      - name: Verify zig cache contains only zig toolchain\n' \
  $'      - name: Wrapped private fetch before zig save\n        uses: ./.github/actions/wrap-priv\n      - name: Verify zig cache contains only zig toolchain\n'
git -C "$d" add .github/actions/wrap-priv/action.yml
run_case "rejects R3-B2 X5b wrapped private composite before Save zig cache" "$d" 1 "must run before private step"

# 30d. Bypass (R4-B1 Y1b): named deploy key in verify_zig_cache step env.
d="$(make_repo mut-r4-b1-y1b-verify-zig-secret-env)"
replace_once "$d/.github/workflows/release-linux-static.yml" \
  $'      - name: Verify zig cache contains only zig toolchain\n        id: verify_zig_cache\n' \
  $'      - name: Verify zig cache contains only zig toolchain\n        id: verify_zig_cache\n        env:\n          DEPLOY_KEY: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}\n'
run_case "rejects R4-B1 Y1b secret reference in verify_zig_cache step env" "$d" 1 "verify_zig_cache"

# 30e. Bypass (R4-B1 Y1e): named deploy key in job env before Save zig cache.
d="$(make_repo mut-r4-b1-y1e-job-env-secret-zig-save)"
replace_once "$d/.github/workflows/release-linux-static.yml" \
  $'    runs-on: ${{ matrix.runner }}\n' \
  $'    runs-on: ${{ matrix.runner }}\n    env:\n      DEPLOY_KEY: ${{ secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE }}\n'
run_case "rejects R4-B1 Y1e job env private signal on zig save job" "$d" 1 "job env carries a private signal"

# 31. Live behavioral tests of integrations-tests.yml verify_modcache script:
#     (a) clean modcache passes,
#     (b) read-only 0555/0444 keploy/integrations module tree fails with exact reason (Nit 6),
#     (c) cache/vcs/*.info with uppercase SSH Keploy:Integrations fails (kills W2),
#     (d) unreadable subdir (chmod 000) causes fatal find error (kills W3),
#     (e) redirected GOCACHE inside ~/go/pkg/mod/cache/gobuild fails closed (B3),
#     (f) hashed build-cache file containing private import path inside ~/go/pkg/mod fails closed (B3 content scan).
cases=$((cases + 1))
python3 - "$root/.github/workflows/integrations-tests.yml" "$work/verify-modcache.sh" <<'PY'
import sys, yaml
doc = yaml.safe_load(open(sys.argv[1], "r", encoding="utf-8"))
steps = doc["jobs"]["integrations-tests"]["steps"]
st = [s for s in steps if isinstance(s, dict) and s.get("id") == "verify_modcache"][0]
open(sys.argv[2], "w", encoding="utf-8").write(st["run"])
PY

live_ok=1
run_verify_modcache() {
  local h="$1" gc="$2"
  env -u GOMODCACHE -u GOPATH HOME="$h" GOCACHE="$gc" bash "$work/verify-modcache.sh" 2>&1
}

# (a) clean modcache
h_clean="$work/home-clean"
mkdir -p "$h_clean/go/pkg/mod/github.com/example/pub@v1.0.0" "$h_clean/go/pkg/mod/cache/vcs" "$work/gc-clean"
printf 'git3:https://github.com/example/pub\n' > "$h_clean/go/pkg/mod/cache/vcs/abc.info"
if ! out="$(run_verify_modcache "$h_clean" "$work/gc-clean")"; then
  echo "FAIL - live verify_modcache (a): clean modcache failed: $out"
  live_ok=0
fi

# (b) read-only extracted private module tree (Go's 0555/0444 permissions)
h_ro="$work/home-ro"
mkdir -p "$h_ro/go/pkg/mod/github.com/keploy/integrations@v0.0.0" "$work/gc-ro"
printf 'package priv\n' > "$h_ro/go/pkg/mod/github.com/keploy/integrations@v0.0.0/secret.go"
chmod 0444 "$h_ro/go/pkg/mod/github.com/keploy/integrations@v0.0.0/secret.go"
chmod 0555 "$h_ro/go/pkg/mod/github.com/keploy/integrations@v0.0.0"
rc=0
out="$(run_verify_modcache "$h_ro" "$work/gc-ro")" || rc=$?
if [ "$rc" -eq 0 ] || ! printf '%s\n' "$out" | grep -qF "private keploy/integrations found"; then
  echo "FAIL - live verify_modcache (b): expected private keploy/integrations error, got rc=$rc out=$out"
  live_ok=0
fi

# (c) cache/vcs/*.info with uppercase SSH Keploy:Integrations (kills W2)
h_vcs="$work/home-vcs"
mkdir -p "$h_vcs/go/pkg/mod/cache/vcs" "$work/gc-vcs"
printf 'git3:git@github.com:Keploy:Integrations\n' > "$h_vcs/go/pkg/mod/cache/vcs/deadbeef.info"
rc=0
out="$(run_verify_modcache "$h_vcs" "$work/gc-vcs")" || rc=$?
if [ "$rc" -eq 0 ] || ! printf '%s\n' "$out" | grep -qF "private keploy/integrations VCS metadata found"; then
  echo "FAIL - live verify_modcache (c): expected VCS metadata error (W2), got rc=$rc out=$out"
  live_ok=0
fi

# (d) unreadable directory causes fatal find error (kills W3; skip only if running as root)
if [ "$(id -u)" -ne 0 ]; then
  h_perm="$work/home-perm"
  mkdir -p "$h_perm/go/pkg/mod/unreadable" "$work/gc-perm"
  chmod 000 "$h_perm/go/pkg/mod/unreadable"
  rc=0
  out="$(run_verify_modcache "$h_perm" "$work/gc-perm")" || rc=$?
  chmod 0700 "$h_perm/go/pkg/mod/unreadable"
  if [ "$rc" -eq 0 ]; then
    echo "FAIL - live verify_modcache (d): unreadable dir did not fail closed (W3): $out"
    live_ok=0
  fi
fi

# (e) redirected GOCACHE inside ~/go/pkg/mod/cache/gobuild (B3)
h_gc="$work/home-gc-redirect"
mkdir -p "$h_gc/go/pkg/mod/cache/gobuild"
rc=0
out="$(run_verify_modcache "$h_gc" "$h_gc/go/pkg/mod/cache/gobuild")" || rc=$?
if [ "$rc" -eq 0 ] || ! printf '%s\n' "$out" | grep -qF "GOCACHE"; then
  echo "FAIL - live verify_modcache (e): redirected GOCACHE not rejected (B3), rc=$rc out=$out"
  live_ok=0
fi

# (f) opaque binary/hashed file containing private import path inside ~/go/pkg/mod (B3 content scan)
h_bin="$work/home-bin-content"
mkdir -p "$h_bin/go/pkg/mod/github.com/example/pub@v1.0.0" "$work/gc-bin"
printf '\x00\x01binary-obj github.com/keploy/integrations/pkg/secret\x00' > "$h_bin/go/pkg/mod/github.com/example/pub@v1.0.0/obj.dat"
rc=0
out="$(run_verify_modcache "$h_bin" "$work/gc-bin")" || rc=$?
if [ "$rc" -eq 0 ] || ! printf '%s\n' "$out" | grep -qF "private keploy/integrations content found"; then
  echo "FAIL - live verify_modcache (f): binary private import path content not rejected (B3), rc=$rc out=$out"
  live_ok=0
fi

# (g) R3-B1: real `go mod tidy` against an offline file:// GOPROXY creates
# ~/go/pkg/mod/cache/lock (regular file); verify_modcache MUST pass rc=0,
# while a cache/lock/ directory carrying private data MUST fail closed rc=1.
h_tidy="$work/home-tidy"
proxy_dir="$work/goproxy"
mod_proj="$work/mod-proj"
mkdir -p "$h_tidy" "$work/gc-tidy" "$mod_proj"
python3 - "$proxy_dir" <<'PY'
import os, sys, zipfile
base = os.path.join(sys.argv[1], "example.com", "pubmod", "@v")
os.makedirs(base, exist_ok=True)
open(os.path.join(base, "list"), "w", encoding="utf-8").write("v1.0.0\n")
open(os.path.join(base, "v1.0.0.info"), "w", encoding="utf-8").write('{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}\n')
open(os.path.join(base, "v1.0.0.mod"), "w", encoding="utf-8").write("module example.com/pubmod\n\ngo 1.21\n")
with zipfile.ZipFile(os.path.join(base, "v1.0.0.zip"), "w") as zf:
    zf.writestr("example.com/pubmod@v1.0.0/go.mod", "module example.com/pubmod\n\ngo 1.21\n")
    zf.writestr("example.com/pubmod@v1.0.0/pub.go", "package pubmod\n\nconst Greeting = \"ok\"\n")
PY
cat > "$mod_proj/go.mod" <<'GOMOD'
module example.com/consumer

go 1.21

require example.com/pubmod v1.0.0
GOMOD
cat > "$mod_proj/main.go" <<'GOFILE'
package main

import _ "example.com/pubmod"

func main() {}
GOFILE
if ! tidy_out="$(cd "$mod_proj" && env -u GOMODCACHE -u GOPATH HOME="$h_tidy" GOCACHE="$work/gc-tidy" GOPROXY="file://$proxy_dir" GOSUMDB=off go mod tidy 2>&1)"; then
  echo "FAIL - live verify_modcache (g): offline go mod tidy failed: $tidy_out"
  live_ok=0
elif [ ! -f "$h_tidy/go/pkg/mod/cache/lock" ]; then
  echo "FAIL - live verify_modcache (g): expected go mod tidy to create $h_tidy/go/pkg/mod/cache/lock"
  live_ok=0
elif ! out="$(run_verify_modcache "$h_tidy" "$work/gc-tidy")"; then
  echo "FAIL - live verify_modcache (g): clean go mod tidy cache with cache/lock failed (R3-B1): $out"
  live_ok=0
fi

h_lockdir="$work/home-lockdir"
mkdir -p "$h_lockdir/go/pkg/mod/cache/lock" "$work/gc-lockdir"
printf 'package priv // keploy/integrations\n' > "$h_lockdir/go/pkg/mod/cache/lock/leak.go"
rc=0
out="$(run_verify_modcache "$h_lockdir" "$work/gc-lockdir")" || rc=$?
if [ "$rc" -eq 0 ] || ! printf '%s\n' "$out" | grep -qF "unexpected entries under"; then
  echo "FAIL - live verify_modcache (g2): cache/lock directory not rejected, rc=$rc out=$out"
  live_ok=0
fi

if [ "$live_ok" -eq 1 ]; then
  echo "ok   - live verify_modcache passes clean and real go mod tidy (cache/lock), fails closed on ro-tree, uppercase SSH vcs, find error, GOCACHE redirect, lock dir, and binary content"
else
  failures=$((failures + 1))
fi

# 32. Live behavioral tests of verify_zig_cache (R3-B2) in both release-linux-static.yml and release.yml:
#     (a) clean .zig/zig/zig passes rc=0,
#     (b) private content planted inside .zig/zig/parsers/secret.go (X5) fails closed rc=1.
cases=$((cases + 1))
zig_live_ok=1
for wf_job in ".github/workflows/release-linux-static.yml:build-linux-static" ".github/workflows/release.yml:build-linux"; do
  wf_rel="${wf_job%%:*}"
  job_key="${wf_job##*:}"
  vzig_script="$work/verify-zig-${job_key}.sh"
  python3 - "$root/$wf_rel" "$job_key" "$vzig_script" <<'PY'
import sys, yaml
doc = yaml.safe_load(open(sys.argv[1], "r", encoding="utf-8"))
steps = doc["jobs"][sys.argv[2]]["steps"]
st = [s for s in steps if isinstance(s, dict) and s.get("id") == "verify_zig_cache"][0]
open(sys.argv[3], "w", encoding="utf-8").write(st["run"])
PY
  ws_clean="$work/ws-zig-clean-${job_key}"
  mkdir -p "$ws_clean/.zig/zig"
  printf '#!/bin/sh\necho 0.14.0\n' > "$ws_clean/.zig/zig/zig"
  chmod +x "$ws_clean/.zig/zig/zig"
  if ! out="$(GITHUB_WORKSPACE="$ws_clean" bash "$vzig_script" 2>&1)"; then
    echo "FAIL - live verify_zig_cache ($wf_rel clean): $out"
    zig_live_ok=0
  fi

  ws_leak="$work/ws-zig-leak-${job_key}"
  mkdir -p "$ws_leak/.zig/zig/parsers"
  printf '#!/bin/sh\necho 0.14.0\n' > "$ws_leak/.zig/zig/zig"
  chmod +x "$ws_leak/.zig/zig/zig"
  printf 'module github.com/keploy/integrations\n' > "$ws_leak/.zig/zig/parsers/go.mod"
  rc=0
  out="$(GITHUB_WORKSPACE="$ws_leak" bash "$vzig_script" 2>&1)" || rc=$?
  if [ "$rc" -eq 0 ] || ! printf '%s\n' "$out" | grep -qF "private keploy/integrations content found"; then
    echo "FAIL - live verify_zig_cache ($wf_rel X5 content leak): expected content error, got rc=$rc out=$out"
    zig_live_ok=0
  fi
done
if [ "$zig_live_ok" -eq 1 ]; then
  echo "ok   - live verify_zig_cache passes clean and fails closed on R3-B2 X5 private content inside .zig/zig/"
else
  failures=$((failures + 1))
fi

if [ "$failures" -gt 0 ]; then
  echo "check-private-parser-caches tests: $failures of $cases failed" >&2
  exit 1
fi
echo "check-private-parser-caches tests: all $cases cases pass"
