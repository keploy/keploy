#!/usr/bin/env bash
# Contract guard: the OSS release workflow (.github/workflows/release.yml) and
# goreleaser.yaml must never build or publish an unsigned Windows release asset.
# Windows users install the Authenticode-signed binary from
# https://keploy.io/ent/dl/ (via https://keploy.io/docs/installation/windows-installation/).
set -euo pipefail

repo=$(cd "$(dirname "$0")/../../.." && pwd)

yaml_to_json() {
  if python3 -c "import yaml" 2>/dev/null; then
    python3 -c 'import json, sys, yaml; print(json.dumps(yaml.safe_load(open(sys.argv[1], encoding="utf-8"))))' "$1"
  elif command -v ruby >/dev/null 2>&1; then
    ruby -ryaml -rjson -e 'puts JSON.generate(YAML.safe_load(File.read(ARGV[0]), aliases: true))' "$1"
  else
    echo "error: neither python3 PyYAML nor ruby YAML parser is available" >&2
    return 1
  fi
}

check_files() {
  local rel_json gorel_json
  rel_json=$(yaml_to_json "$1")
  gorel_json=$(yaml_to_json "$2")
  python3 - "$1" "$2" "$rel_json" "$gorel_json" <<'PY'
import json, re, sys

rel_path, gorel_path, rel_raw, gorel_raw = sys.argv[1:5]
rel = json.loads(rel_raw) or {}
gorel = json.loads(gorel_raw) or {}

errors = []

FORBIDDEN = re.compile(r"(windows|mingw|\.exe\b)", re.IGNORECASE)

def scan_tree(obj, file_path, path=""):
    if isinstance(obj, dict):
        for k, v in obj.items():
            ks = str(k)
            cur = f"{path}.{ks}" if path else ks
            m = FORBIDDEN.search(ks)
            if m:
                errors.append(f"{file_path}: key '{cur}' matches forbidden Windows token '{m.group(0)}'")
            scan_tree(v, file_path, cur)
    elif isinstance(obj, list):
        for i, v in enumerate(obj):
            scan_tree(v, file_path, f"{path}[{i}]")
    elif isinstance(obj, str):
        for lineno, line in enumerate(obj.splitlines(), 1):
            # Ignore pure shell comments inside multi-line run blocks.
            stripped = line.lstrip()
            if stripped.startswith("#"):
                continue
            m = FORBIDDEN.search(line)
            if m:
                errors.append(f"{file_path}: {path} (line {lineno}) matches forbidden Windows token '{m.group(0)}'")

scan_tree(rel, rel_path)
scan_tree(gorel, gorel_path)

# GoReleaser defaults to goos=[linux, darwin, windows] whenever `builds` or a
# build's `goos` is omitted (unless `targets` is explicitly specified).
builds = gorel.get("builds")
if not isinstance(builds, list) or len(builds) == 0:
    errors.append(f"{gorel_path}: builds must be explicitly non-empty (GoReleaser defaults include windows)")
else:
    for idx, b in enumerate(builds):
        b = b or {}
        bid = str(b.get("id") or f"builds[{idx}]")
        if not b.get("goos") and not b.get("targets"):
            errors.append(f"{gorel_path}: build '{bid}' omits both goos and targets (GoReleaser defaults include windows)")

if errors:
    for e in errors:
        print("FAIL:", e, file=sys.stderr)
    sys.exit(1)
PY
}

echo "== live repo release.yml + goreleaser.yaml must publish no Windows asset"
check_files "$repo/.github/workflows/release.yml" "$repo/goreleaser.yaml"
echo "PASS: live repo publishes no Windows asset"

# Self-tests proving the guard catches every reintroduction vector.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

expect_fail() {
  local desc="$1"
  local r="$2"
  local g="$3"
  local err="$tmp/err.txt"
  if check_files "$r" "$g" >"$tmp/out.txt" 2>"$err"; then
    echo "FAIL: guard missed: $desc" >&2
    exit 1
  fi
  if ! grep -q '^FAIL:' "$err"; then
    echo "FAIL: guard errored without FAIL diagnostic for: $desc" >&2
    cat "$err" >&2
    exit 1
  fi
  echo "PASS: guard rejected: $desc"
}

cp "$repo/.github/workflows/release.yml" "$tmp/rel-ok.yml"
cp "$repo/goreleaser.yaml" "$tmp/gorel-ok.yaml"

cat >"$tmp/rel-job.yml" <<'EOF'
jobs:
  build-windows:
    runs-on: windows-latest
    steps: []
  release:
    needs: [build-linux, build-darwin, build-windows]
    steps: []
EOF
expect_fail "build-windows job in release.yml" "$tmp/rel-job.yml" "$tmp/gorel-ok.yaml"

cat >"$tmp/rel-asset.yml" <<'EOF'
jobs:
  release:
    needs: [build-linux]
    steps:
      - name: Publish
        run: echo release-assets/keploy_windows_amd64
EOF
expect_fail "keploy_windows asset in release step" "$tmp/rel-asset.yml" "$tmp/gorel-ok.yaml"

cat >"$tmp/rel-matrix.yml" <<'EOF'
jobs:
  build-native:
    strategy:
      matrix:
        include:
          - os: windows
            runner: windows-latest
    runs-on: ${{ matrix.runner }}
    steps: []
EOF
expect_fail "strategy.matrix Windows runner in release.yml" "$tmp/rel-matrix.yml" "$tmp/gorel-ok.yaml"

cat >"$tmp/rel-reusable.yml" <<'EOF'
jobs:
  pkg:
    uses: ./.github/workflows/build-windows.yml
    with:
      os: windows
EOF
expect_fail "reusable workflow job.uses/job.with in release.yml" "$tmp/rel-reusable.yml" "$tmp/gorel-ok.yaml"

cat >"$tmp/rel-action.yml" <<'EOF'
jobs:
  pkg:
    runs-on: ubuntu-latest
    steps:
      - uses: ./.github/actions/windows-binary
EOF
expect_fail "step.uses referencing windows action in release.yml" "$tmp/rel-action.yml" "$tmp/gorel-ok.yaml"

cat >"$tmp/rel-env.yml" <<'EOF'
jobs:
  build-cross:
    runs-on: ubuntu-latest
    steps:
      - name: Cross build
        env:
          GOOS: windows
        run: go build -o out/keploy .
EOF
expect_fail "GOOS: windows in step env" "$tmp/rel-env.yml" "$tmp/gorel-ok.yaml"

cat >"$tmp/rel-loop.yml" <<'EOF'
jobs:
  build-cross:
    runs-on: ubuntu-latest
    steps:
      - name: Cross build
        run: |
          for os in linux darwin windows; do
            GOOS="$os" CC=x86_64-w64-mingw32-gcc go build -o out/app.exe .
          done
EOF
expect_fail "loop/mingw/.exe in run step" "$tmp/rel-loop.yml" "$tmp/gorel-ok.yaml"

cat >"$tmp/rel-key.yml" <<'EOF'
jobs:
  build-cross:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        windows: [true]
    steps: []
EOF
expect_fail "windows dict key in strategy.matrix" "$tmp/rel-key.yml" "$tmp/gorel-ok.yaml"

cat >"$tmp/gorel-win.yaml" <<'EOF'
archives:
  - id: default
    builds: [keploy]
builds:
  - id: keploy
    goos: [linux, darwin, windows]
EOF
expect_fail "goos: windows in goreleaser.yaml" "$tmp/rel-ok.yml" "$tmp/gorel-win.yaml"

cat >"$tmp/gorel-id.yaml" <<'EOF'
archives:
  - id: default
    ids: [keploy, keploy-windows]
builds:
  - id: keploy-windows
    goos: [linux]
EOF
expect_fail "keploy-windows build/archive ids in goreleaser.yaml" "$tmp/rel-ok.yml" "$tmp/gorel-id.yaml"

cat >"$tmp/gorel-empty-builds.yaml" <<'EOF'
archives:
  - id: default
EOF
expect_fail "omitted builds in goreleaser.yaml" "$tmp/rel-ok.yml" "$tmp/gorel-empty-builds.yaml"

cat >"$tmp/gorel-default-goos.yaml" <<'EOF'
archives:
  - id: default
    builds: [keploy]
builds:
  - id: keploy
EOF
expect_fail "omitted goos (GoReleaser default includes windows)" "$tmp/rel-ok.yml" "$tmp/gorel-default-goos.yaml"

cat >"$tmp/gorel-targets.yaml" <<'EOF'
archives:
  - id: default
    builds: [keploy]
builds:
  - id: keploy
    targets: [linux_amd64, windows_amd64]
EOF
expect_fail "windows_amd64 in goreleaser targets" "$tmp/rel-ok.yml" "$tmp/gorel-targets.yaml"

cat >"$tmp/gorel-format-override.yaml" <<'EOF'
archives:
  - id: default
    builds: [keploy]
    format_overrides:
      - goos: windows
        format: binary
builds:
  - id: keploy
    goos: [linux]
EOF
expect_fail "windows format_overrides in goreleaser.yaml" "$tmp/rel-ok.yml" "$tmp/gorel-format-override.yaml"

cat >"$tmp/gorel-extra-files.yaml" <<'EOF'
release:
  extra_files:
    - glob: dist/keploy.exe
builds:
  - id: keploy
    goos: [linux]
EOF
expect_fail ".exe in goreleaser release.extra_files" "$tmp/rel-ok.yml" "$tmp/gorel-extra-files.yaml"

echo "release-no-windows-asset: all checks pass"
