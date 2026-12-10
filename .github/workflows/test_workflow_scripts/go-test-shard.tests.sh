#!/usr/bin/env bash
# go-test-shard.tests.sh — unit tests for go-test-shard.sh and structural
# invariants for .github/workflows/go-test.yaml.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "$here/../../.." && pwd)"
shard_sh="$here/go-test-shard.sh"
wf="$repo_root/.github/workflows/go-test.yaml"
action="$repo_root/.github/actions/go-test-setup/action.yml"

cases=0
fails=0

pass() { cases=$((cases + 1)); }
fail() {
  cases=$((cases + 1))
  fails=$((fails + 1))
  echo "FAIL: $*" >&2
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# 1. Exact disjoint partition over a realistic package list (heavy + non-heavy + future package).
cat > "$tmp/pkgs.txt" << 'EOF'
go.keploy.io/server/v3/pkg/client/app
go.keploy.io/server/v3/pkg/service/record
go.keploy.io/server/v3/pkg/matcher/learn
go.keploy.io/server/v3/pkg/agent/proxy
go.keploy.io/server/v3/pkg/service/replay
go.keploy.io/server/v3/pkg/agent/proxy/integrations/http
go.keploy.io/server/v3/pkg/platform/http
go.keploy.io/server/v3/utils
go.keploy.io/server/v3/pkg
go.keploy.io/server/v3/pkg/service/mock
go.keploy.io/server/v3/pkg/platform/yaml/mockdb
go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer
go.keploy.io/server/v3/pkg/platform/yaml/mapdb
go.keploy.io/server/v3/pkg/brandnew/futurepkg
go.keploy.io/server/v3/cli
go.keploy.io/server/v3/config
go.keploy.io/server/v3/internal/starvetest
go.keploy.io/server/v3/pkg/agent/netnames
go.keploy.io/server/v3/pkg/agent/routes
go.keploy.io/server/v3/pkg/agent/token
go.keploy.io/server/v3/pkg/models
go.keploy.io/server/v3/pkg/service/tools
go.keploy.io/server/v3/pkg/service/utgen
go.keploy.io/server/v3/utils/log
go.keploy.io/server/v3/utils/stall
EOF

for total in 1 2 3 4 5; do
  : > "$tmp/union.$total"
  for ((s = 0; s < total; s++)); do
    bash "$shard_sh" --stdin "$s" "$total" < "$tmp/pkgs.txt" > "$tmp/s.$total.$s"
    cat "$tmp/s.$total.$s" >> "$tmp/union.$total"
  done
  want="$(LC_ALL=C sort -u "$tmp/pkgs.txt")"
  got_sorted="$(LC_ALL=C sort "$tmp/union.$total")"
  got_uniq="$(LC_ALL=C sort -u "$tmp/union.$total")"
  if [ "$got_sorted" != "$got_uniq" ]; then
    fail "partition total=$total has duplicate package assignments"
  elif [ "$got_sorted" != "$want" ]; then
    fail "partition total=$total union differs from input package list"
  else
    pass
  fi
done

# 2. Top-3 heaviest packages land on 3 distinct shards for total=3.
s0="$(cat "$tmp/s.3.0")"
s1="$(cat "$tmp/s.3.1")"
s2="$(cat "$tmp/s.3.2")"
if grep -qx 'go.keploy.io/server/v3/pkg/client/app' <<< "$s0" &&
   grep -qx 'go.keploy.io/server/v3/pkg/service/record' <<< "$s1" &&
   grep -qx 'go.keploy.io/server/v3/pkg/matcher/learn' <<< "$s2"; then
  pass
else
  fail "top-3 heavy packages were not spread across shards 0, 1, 2"
fi

# 3. Serpentine balance: 4th heaviest (agent/proxy) lands on shard 2, 5th (service/replay) on shard 1, 6th (http) on shard 0.
if grep -qx 'go.keploy.io/server/v3/pkg/agent/proxy' <<< "$s2" &&
   grep -qx 'go.keploy.io/server/v3/pkg/service/replay' <<< "$s1" &&
   grep -qx 'go.keploy.io/server/v3/pkg/agent/proxy/integrations/http' <<< "$s0"; then
  pass
else
  fail "serpentine heavy-package spread broken for ranks 4-6"
fi

# 4. Unsorted / duplicate stdin produces identical deterministic output.
{ cat "$tmp/pkgs.txt"; tac "$tmp/pkgs.txt"; } > "$tmp/dup.txt"
for s in 0 1 2; do
  got_dup="$(bash "$shard_sh" --stdin "$s" 3 < "$tmp/dup.txt")"
  want_s="$(cat "$tmp/s.3.$s")"
  if [ "$got_dup" = "$want_s" ]; then
    pass
  else
    fail "unsorted/duplicate input changed shard $s output"
  fi
done

# 5. Fail-closed argument & empty-input validation.
for bad in \
  "" \
  "0" \
  "0 0" \
  "3 3" \
  "4 3" \
  "-1 3" \
  "a 3" \
  "0 b"; do
  # shellcheck disable=SC2086
  if bash "$shard_sh" --stdin $bad < "$tmp/pkgs.txt" >/dev/null 2>&1; then
    fail "invalid args '$bad' unexpectedly succeeded"
  else
    pass
  fi
done

if printf '\n  \n' | bash "$shard_sh" --stdin 0 3 >/dev/null 2>&1; then
  fail "empty package list unexpectedly succeeded"
else
  pass
fi

# 6. Structural invariants on go-test.yaml and go-test-setup/action.yml.
load_yaml_json() {
  if python3 -c "import yaml" 2>/dev/null; then
    python3 -c 'import json, sys, yaml; print(json.dumps(yaml.safe_load(open(sys.argv[1]))))' "$1"
  elif command -v ruby >/dev/null 2>&1; then
    ruby -ryaml -rjson -e 'puts JSON.generate(YAML.safe_load(File.read(ARGV[0]), aliases: true))' "$1"
  else
    echo "error: neither python3 PyYAML nor ruby YAML parser is available" >&2
    return 1
  fi
}
wf_json="$(load_yaml_json "$wf")"
act_json="$(load_yaml_json "$action")"
python3 - "$wf" "$wf_json" "$act_json" << 'PYEOF'
import json, sys

wf_path, wf_json, act_json = sys.argv[1], sys.argv[2], sys.argv[3]
wf_raw = open(wf_path).read()
wf = json.loads(wf_json)
act = json.loads(act_json)

assert act["runs"]["using"] == "composite", "go-test-setup must be a composite action"
assert any(s.get("uses") == "actions/setup-go@v6" for s in act["runs"]["steps"]), "go-test-setup must use actions/setup-go@v6"
assert "inputs" not in act or "allow-userns" not in act.get("inputs", {}), "userns lift must be unconditional in go-test-setup"
act_runs = "\n".join(s.get("run", "") for s in act["runs"]["steps"])
assert "kernel.apparmor_restrict_unprivileged_userns=0" in act_runs, "go-test-setup must lift apparmor userns restriction"
for s in act["runs"]["steps"]:
    if "apparmor_restrict_unprivileged_userns=0" in s.get("run", ""):
        assert "if" not in s, "apparmor userns step must not be conditional"
assert wf["name"] == "Go-Test", f"workflow name changed: {wf['name']}"
wf_env = wf.get("env", {})
for req_env in (
    "KEPLOY_INTERNAL",
    "CGO_ENABLED",
    "KEPLOY_TEST_IPV6_REQUIRED",
    "KEPLOY_TEST_USERNS_REQUIRED",
    "KEPLOY_TEST_CPU_HOLD",
    "KEPLOY_TEST_STORAGE_IO_REQUIRED",
):
    assert wf_env.get(req_env) == "1", f"go-test.yaml must preserve workflow env {req_env}: 1"
assert " -short" not in wf_raw, "go-test.yaml must never pass -short"

jobs = wf["jobs"]
assert "test" in jobs, "aggregator job 'test' missing"
agg = jobs["test"]
assert agg["name"] == "go-test", f"aggregator display name must stay 'go-test', got {agg.get('name')}"
assert agg.get("if") == "always()", "aggregator must run with if: always()"

siblings = sorted(j for j in jobs if j != "test")
needs = sorted(agg["needs"])
assert needs == siblings, f"aggregator needs {needs} != sibling jobs {siblings}"

# Verify aggregator derives all job results dynamically from toJSON(needs) and fails closed
assert agg.get("env", {}).get("NEEDS_JSON") == "${{ toJSON(needs) }}", "aggregator must pass NEEDS_JSON: ${{ toJSON(needs) }}"
agg_run = "\n".join(s.get("run", "") for s in agg["steps"])
assert 'if [ "$res" != "success" ]' in agg_run, "aggregator must fail closed on any non-success result"

import subprocess
def run_agg(payload):
    return subprocess.run(
        ["bash", "-c", agg_run],
        env={"PATH": "/usr/local/bin:/usr/bin:/bin", "NEEDS_JSON": json.dumps(payload)},
        capture_output=True, text=True,
    )

ok_payload = {j: {"result": "success"} for j in siblings}
r = run_agg(ok_payload)
assert r.returncode == 0, f"aggregator failed on all-success payload: {r.stdout} {r.stderr}"
r = run_agg({})
assert r.returncode != 0, "aggregator passed on empty needs payload"
for malformed in ({"a": 1}, {"a": {"result": "success"}, "b": 5}, []):
    r = run_agg(malformed)
    assert r.returncode != 0, f"aggregator passed on malformed payload {malformed!r}"
for job_name in siblings:
    for bad_state in ("failure", "cancelled", "skipped", ""):
        bad_payload = dict(ok_payload)
        bad_payload[job_name] = {"result": bad_state}
        r = run_agg(bad_payload)
        assert r.returncode != 0, f"aggregator passed when {job_name} had result={bad_state!r}"

# Every job must have timeout-minutes <= 45 (well under the 60m ceiling)
for jname, jdef in jobs.items():
    tm = jdef.get("timeout-minutes")
    assert isinstance(tm, int) and 1 <= tm <= 45, f"job {jname} timeout-minutes={tm} out of [1, 45]"

# Unit matrix shards must be contiguous 0..total-1 and pass matrix shard/total + required env
unit = jobs["unit"]
matrix = unit["strategy"]["matrix"]
totals = matrix["total"]
assert len(totals) == 1 and totals[0] >= 2, f"unexpected unit matrix total: {totals}"
total = totals[0]
assert matrix["shard"] == list(range(total)), f"unit shards {matrix['shard']} != 0..{total-1}"
assert unit["strategy"].get("fail-fast") is False, "unit matrix must set fail-fast: false"
unit_test_steps = [s for s in unit.get("steps", []) if "go-test-shard.sh" in s.get("run", "")]
assert len(unit_test_steps) == 1, "expected exactly one unit step calling go-test-shard.sh"
unit_step = unit_test_steps[0]
assert unit_step.get("env", {}).get("KEPLOY_TEST_REAL_DOCKER") == "1", "unit step missing KEPLOY_TEST_REAL_DOCKER: 1"
assert unit_step.get("env", {}).get("GOTMPDIR", "").startswith("/tmp/keploy-go-test-"), "unit step missing long GOTMPDIR"
assert 'go-test-shard.sh" "${{ matrix.shard }}" "${{ matrix.total }}"' in unit_step["run"], "unit step must pass matrix shard and total to go-test-shard.sh"

# race-proxy matrix shards must be contiguous 0..total-1 (total >= 3),
# preserve -race -count=1 -timeout 15m without -run/-skip/-short/GOFLAGS
# filters or bypasses, and partition all four agent subtrees via
# go-test-shard.sh --stdin.
import re
race_proxy = jobs["race-proxy"]
assert "if" not in race_proxy, "race-proxy job must not carry a conditional if:"
assert not race_proxy.get("continue-on-error"), "race-proxy job must not set continue-on-error"
rp_matrix = race_proxy["strategy"]["matrix"]
rp_totals = rp_matrix["total"]
assert len(rp_totals) == 1 and rp_totals[0] >= 3, f"unexpected race-proxy matrix total: {rp_totals}"
rp_total = rp_totals[0]
assert rp_matrix["shard"] == list(range(rp_total)), f"race-proxy shards {rp_matrix['shard']} != 0..{rp_total-1}"
assert race_proxy["strategy"].get("fail-fast") is False, "race-proxy matrix must set fail-fast: false"
rp_steps = [s for s in race_proxy.get("steps", []) if "go-test-shard.sh" in s.get("run", "")]
assert len(rp_steps) == 1, "expected exactly one race-proxy step calling go-test-shard.sh"
rp_step = rp_steps[0]
assert "if" not in rp_step, "race-proxy test step must not carry a conditional if:"
assert not rp_step.get("continue-on-error"), "race-proxy test step must not set continue-on-error"
rp_run = rp_step["run"]
rp_lines = [ln.strip() for ln in rp_run.splitlines() if ln.strip() and not ln.strip().startswith("#")]
assert "set -euo pipefail" in rp_lines, "race-proxy step must enable set -euo pipefail"
expected_pipe = 'pkg_list=$(go list ./pkg/agent/proxy/... ./pkg/agent/netnames/... ./pkg/agent/routes/... ./pkg/agent/token/... | bash "$GITHUB_WORKSPACE/.github/workflows/test_workflow_scripts/go-test-shard.sh" --stdin "${{ matrix.shard }}" "${{ matrix.total }}")'
assert expected_pipe in rp_lines, "race-proxy step must pipe all four agent subtrees directly into go-test-shard.sh --stdin"
assert 'mapfile -t pkgs <<< "$pkg_list"' in rp_lines, "race-proxy step must populate pkgs via mapfile"
assert 'go test -race -count=1 -timeout 15m "${pkgs[@]}"' in rp_lines, "race-proxy step must invoke go test -race -count=1 -timeout 15m \"${pkgs[@]}\" cleanly on its own line"
assert not any(re.search(r"(^|\s)pkgs\s*=", ln) for ln in rp_lines), "race-proxy step must not overwrite pkgs array"
forbidden_flag_re = re.compile(r"(?:^|[\s'\"=])(?:-(?:test\.)?(?:run|skip|short)(?:$|[=\s'\"])|GOFLAGS)")
assert not forbidden_flag_re.search(rp_run), f"race-proxy step contains forbidden test filter or GOFLAGS: {rp_run}"
for env_map in (wf.get("env") or {}, race_proxy.get("env") or {}, rp_step.get("env") or {}):
    assert "GOFLAGS" not in env_map, "GOFLAGS must not be set on go-test / race-proxy"

# All required suites must be present across jobs
all_runs = "\n".join(s.get("run", "") for j in jobs.values() for s in j.get("steps", []))
required_snippets = [
    "go-test-shard.sh",
    "KEPLOY_PROVEN=1 KEPLOY_LEARN_SET_EVERY_CACHE=1 go test -count=1 ./pkg/matcher/learn/",
    "KEPLOY_PROVEN=1 KEPLOY_LEARN_LAZY_EVERY_RAW=1 go test -count=1 ./pkg/matcher/learn/",
    "go test -race -count=1 -run '^Test(Tracker|Order)",
    "KEPLOY_LARGE_STREAM_MIB=256 go test -count=1 -timeout 20m -v",
    "KEPLOY_TEST_KCMP_REQUIRED=1 /tmp/utils.test",
    "KEPLOY_TEST_KCMP_REQUIRED=1 /tmp/http.test",
    "KEPLOY_TEST_CPU_HOLD=1 KEPLOY_TEST_POLICY_RESTORE_REQUIRED=1 /tmp/starvetest.test",
    "sudo /tmp/hooks-linux.test",
    expected_pipe,
    'go test -race -count=1 -timeout 15m "${pkgs[@]}"',
    "go test -race -count=1 -timeout 15m ./pkg/platform/yaml/mapdb/",
    "go test -race -count=1 -timeout 20m ./pkg/service/replay/",
]
for snip in required_snippets:
    assert snip in all_runs, f"missing required test command in go-test.yaml: {snip}"

# MySQL service must be present on both unit and race-proxy
for jname in ("unit", "race-proxy"):
    assert "mysql" in jobs[jname].get("services", {}), f"{jname} missing mysql service"
    assert jobs[jname].get("env", {}).get("KEPLOY_TEST_MYSQL_REQUIRED") == "1", f"{jname} missing KEPLOY_TEST_MYSQL_REQUIRED"
PYEOF
pass

# 7. Exact-once partition guard over REAL repo packages and REAL Test|Fuzz|Example
#    functions across the exact subtrees declared in go-test.yaml's race-proxy job.
python3 - "$repo_root" "$shard_sh" "$wf_json" << 'PYEOF'
import json, os, re, subprocess, sys

repo_root, shard_sh, wf_json = sys.argv[1], sys.argv[2], sys.argv[3]
wf = json.loads(wf_json)
rp_job = wf["jobs"]["race-proxy"]
rp_total = rp_job["strategy"]["matrix"]["total"][0]
rp_step = [s for s in rp_job["steps"] if "go-test-shard.sh" in s.get("run", "")][0]
m_list = re.search(r"go list\s+([^\n|]+?)\s*\|", rp_step["run"])
assert m_list, "could not parse go list subtrees from race-proxy step"
roots = [tok.removeprefix("./").removesuffix("/...") for tok in m_list.group(1).split()]
assert len(roots) >= 4, f"expected >= 4 race-proxy subtrees, got {roots}"
mod = "go.keploy.io/server/v3"

# Discover all real Go packages (matching go list ./... directory skip rules:
# skip '.', '_', and 'testdata') and enumerate every top-level Test|Fuzz|Example
# function with its exact Go testing signature (including multiline signatures).
sym_re = re.compile(
    r"^func\s+(?:"
    r"(Test(?:[A-Z0-9_][A-Za-z0-9_]*)?)\s*\(\s*(?:\w+\s+)?\*testing\.T\s*,?\s*\)"
    r"|(Fuzz(?:[A-Z0-9_][A-Za-z0-9_]*)?)\s*\(\s*(?:\w+\s+)?\*testing\.F\s*,?\s*\)"
    r"|(Example(?:[A-Z0-9_][A-Za-z0-9_]*)?)\s*\(\s*\)"
    r")",
    re.MULTILINE,
)
pkg_symbols = {}
for root in roots:
    abs_root = os.path.join(repo_root, root)
    assert os.path.isdir(abs_root), f"missing subtree {root}"
    for dirpath, dirnames, filenames in os.walk(abs_root):
        dirnames[:] = sorted(
            d for d in dirnames if not d.startswith(".") and not d.startswith("_") and d != "testdata"
        )
        go_files = [f for f in filenames if f.endswith(".go")]
        if not go_files:
            continue
        rel = os.path.relpath(dirpath, repo_root).replace(os.sep, "/")
        imp = f"{mod}/{rel}"
        syms = []
        for fn in sorted(go_files):
            if not fn.endswith("_test.go"):
                continue
            with open(os.path.join(dirpath, fn), "r", encoding="utf-8") as fh:
                for m in sym_re.finditer(fh.read()):
                    name = m.group(1) or m.group(2) or m.group(3)
                    if name == "TestMain":
                        continue
                    syms.append((fn, name))
        pkg_symbols[imp] = syms

all_pkgs = sorted(pkg_symbols.keys())
assert len(all_pkgs) >= 30, f"expected >= 30 real race-proxy packages, got {len(all_pkgs)}"
pkg_input = "\n".join(all_pkgs) + "\n"

pkg_hits = {p: 0 for p in all_pkgs}
sym_hits = {(p, fn, sym): 0 for p, syms in pkg_symbols.items() for (fn, sym) in syms}
shard_pkgs = {}
for s in range(rp_total):
    res = subprocess.run(
        ["bash", shard_sh, "--stdin", str(s), str(rp_total)],
        input=pkg_input, text=True, capture_output=True, check=True,
    )
    assigned = [line.strip() for line in res.stdout.splitlines() if line.strip()]
    assert assigned, f"race-proxy shard {s}/{rp_total} assigned zero packages"
    shard_pkgs[s] = set(assigned)
    for p in assigned:
        assert p in pkg_hits, f"unexpected package {p} returned by shard {s}"
        pkg_hits[p] += 1
        for fn, sym in pkg_symbols[p]:
            sym_hits[(p, fn, sym)] += 1

missing_pkgs = [p for p, c in pkg_hits.items() if c == 0]
dup_pkgs = [p for p, c in pkg_hits.items() if c > 1]
assert not missing_pkgs, f"race-proxy shards dropped packages: {missing_pkgs}"
assert not dup_pkgs, f"race-proxy shards duplicated packages: {dup_pkgs}"

assert len(sym_hits) >= 5000, f"expected >= 5000 Test|Fuzz|Example symbols in race-proxy subtrees, got {len(sym_hits)}"
bad_syms = [(k, c) for k, c in sym_hits.items() if c != 1]
assert not bad_syms, f"Test|Fuzz|Example symbols not covered exactly once: {bad_syms[:10]}"

# The three slowest race-proxy packages must land on three distinct shards.
heavy_three = [
    f"{mod}/pkg/agent/proxy",
    f"{mod}/pkg/agent/proxy/integrations/http",
    f"{mod}/pkg/agent/proxy/integrations/mysql/replayer",
]
heavy_shards = {}
for hp in heavy_three:
    owners = [s for s, ps in shard_pkgs.items() if hp in ps]
    assert len(owners) == 1, f"heavy package {hp} owned by shards {owners}"
    heavy_shards[hp] = owners[0]
assert len(set(heavy_shards.values())) == 3, f"top-3 slow race-proxy packages collided on shards: {heavy_shards}"

# A brand-new future package under pkg/agent/proxy/... automatically joins exactly one shard.
future_pkg = f"{mod}/pkg/agent/proxy/integrations/futureproto"
future_input = "\n".join(all_pkgs + [future_pkg]) + "\n"
future_owners = []
for s in range(rp_total):
    res = subprocess.run(
        ["bash", shard_sh, "--stdin", str(s), str(rp_total)],
        input=future_input, text=True, capture_output=True, check=True,
    )
    if future_pkg in res.stdout.splitlines():
        future_owners.append(s)
assert len(future_owners) == 1, f"future package {future_pkg} assigned to shards {future_owners}, want exactly 1"
PYEOF
pass

if [ "$fails" -ne 0 ]; then
  echo "FAILED: $fails/$cases cases" >&2
  exit 1
fi
echo "PASS: all $cases go-test-shard and go-test.yaml checks succeeded"
