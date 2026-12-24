#!/usr/bin/env bash
# go-test-shard.tests.sh — unit tests for go-test-shard.sh,
# go-test-pkg-shard.sh, and structural invariants for .github/workflows/go-test.yaml.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "$here/../../.." && pwd)"
shard_sh="$here/go-test-shard.sh"
pkg_shard_sh="$here/go-test-pkg-shard.sh"
wf="$repo_root/.github/workflows/go-test.yaml"
ci_scripts_wf="$repo_root/.github/workflows/linux-ci-scripts.yml"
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

# 5. Fail-closed argument & empty-input validation for go-test-shard.sh.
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

# 5b. Unit tests for go-test-pkg-shard.sh (disjoint partition, Benchmark skip,
#     prefix-collision anchoring, batch splitting, fail-closed validation).
cat > "$tmp/tests.txt" << 'EOF'
TestAlpha
TestAlphaExtended
TestBeta
TestGamma
TestDelta
TestEpsilon
TestZeta
TestEta
TestTheta
FuzzSampleOne
ExampleUsage
BenchmarkShouldBeSkipped
EOF

for total in 1 2 3 4; do
  : > "$tmp/tunion.$total"
  for ((s = 0; s < total; s++)); do
    bash "$pkg_shard_sh" plan --list-stdin go.keploy.io/server/v3/pkg/agent/proxy "$s" "$total" < "$tmp/tests.txt" > "$tmp/ts.$total.$s"
    cat "$tmp/ts.$total.$s" >> "$tmp/tunion.$total"
  done
  want="$(grep -v '^Benchmark' "$tmp/tests.txt" | LC_ALL=C sort -u)"
  got_sorted="$(LC_ALL=C sort "$tmp/tunion.$total")"
  got_uniq="$(LC_ALL=C sort -u "$tmp/tunion.$total")"
  if [ "$got_sorted" != "$got_uniq" ]; then
    fail "pkg-shard total=$total has duplicate test assignments"
  elif [ "$got_sorted" != "$want" ]; then
    fail "pkg-shard total=$total union differs from runnable test list"
  else
    pass
  fi
done

# Batch splitting with tiny --max-bytes 256 preserves exact-once regex matching.
python3 - "$pkg_shard_sh" "$tmp/tests.txt" << 'PYEOF'
import re, subprocess, sys

pkg_shard_sh, tests_path = sys.argv[1], sys.argv[2]
raw = open(tests_path).read()
want = sorted(ln.strip() for ln in raw.splitlines() if ln.strip() and not ln.startswith("Benchmark"))
# Build enough synthetic tests to force multiple batches at max-bytes=256.
extra = [f"TestSyntheticLongNameForBatchSplitCaseNumber{i:03d}" for i in range(40)]
full = sorted(want + extra)
inp = "\n".join(full + ["BenchmarkIgnoreMe"]) + "\n"
hits = {t: 0 for t in full}
batch_counts = []
for s in range(3):
    res = subprocess.run(
        ["bash", pkg_shard_sh, "patterns", "--list-stdin", "--max-bytes", "256",
         "go.keploy.io/server/v3/pkg/agent/proxy", str(s), "3"],
        input=inp, text=True, capture_output=True, check=True,
    )
    pats = [ln.strip() for ln in res.stdout.splitlines() if ln.strip()]
    assert len(pats) >= 2, f"expected multi-batch split at max-bytes=256, got {len(pats)}"
    batch_counts.append(len(pats))
    for pat in pats:
        assert len(pat) <= 256, f"pattern exceeded 256 bytes: {len(pat)}"
        assert pat.startswith("^(") and pat.endswith(")$"), f"pattern not anchored: {pat[:40]}"
        rx = re.compile(pat)
        for t in full:
            if rx.search(t):
                hits[t] += 1
bad = [(t, c) for t, c in hits.items() if c != 1]
assert not bad, f"pattern batches did not match every test exactly once: {bad[:10]}"
PYEOF
pass

# Fail-closed validation for go-test-pkg-shard.sh.
for bad_cmd in \
  "bogus pkg 0 2" \
  "plan pkg 0 0" \
  "plan pkg 2 2" \
  "plan --max-bytes 10 pkg 0 2" \
  "plan --timeout bad pkg 0 2" \
  "run --list-stdin pkg 0 2"; do
  # shellcheck disable=SC2086
  if bash "$pkg_shard_sh" $bad_cmd < "$tmp/tests.txt" >/dev/null 2>&1; then
    fail "pkg-shard invalid invocation '$bad_cmd' unexpectedly succeeded"
  else
    pass
  fi
done

if printf 'TestOk\nNotAValidTestSymbol\n' | bash "$pkg_shard_sh" plan --list-stdin pkg 0 2 >/dev/null 2>&1; then
  fail "pkg-shard unexpected symbol line did not fail closed"
else
  pass
fi

if printf '\nBenchmarkOnly\n' | bash "$pkg_shard_sh" plan --list-stdin pkg 0 2 >/dev/null 2>&1; then
  fail "pkg-shard zero runnable tests did not fail closed"
else
  pass
fi

# 6. Structural invariants on go-test.yaml, linux-ci-scripts.yml, and go-test-setup/action.yml.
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
ci_json="$(load_yaml_json "$ci_scripts_wf")"
act_json="$(load_yaml_json "$action")"
python3 - "$wf" "$wf_json" "$ci_json" "$act_json" << 'PYEOF'
import json, re, subprocess, sys

wf_path, wf_json, ci_json, act_json = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
wf_raw = open(wf_path).read()
wf = json.loads(wf_json)
ci_wf = json.loads(ci_json)
act = json.loads(act_json)

# linux-ci-scripts.yml triggers on go-test-pkg-shard.sh for both push and pull_request
ci_on = ci_wf.get("on") or ci_wf.get("true") or {}
for ev in ("push", "pull_request"):
    paths = (ci_on.get(ev) or {}).get("paths") or []
    assert ".github/workflows/test_workflow_scripts/go-test-pkg-shard.sh" in paths, \
        f"linux-ci-scripts.yml {ev}.paths missing go-test-pkg-shard.sh"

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

# race-proxy matrix.include invariants: contiguous 0..total-1 per split pkg and
# for pkgs ("other"), 1-to-1 exclusion list match, no filters or bypasses.
race_proxy = jobs["race-proxy"]
assert "if" not in race_proxy, "race-proxy job must not carry a conditional if:"
assert not race_proxy.get("continue-on-error"), "race-proxy job must not set continue-on-error"
assert race_proxy["strategy"].get("fail-fast") is False, "race-proxy matrix must set fail-fast: false"
rp_include = race_proxy["strategy"]["matrix"].get("include") or []
assert len(rp_include) >= 8, f"expected >= 8 race-proxy matrix entries, got {len(rp_include)}"

labels = [e["label"] for e in rp_include]
assert len(labels) == len(set(labels)), f"duplicate race-proxy matrix labels: {labels}"

pkg_test_groups = {}
other_entries = []
for e in rp_include:
    mode = e.get("mode")
    assert mode in ("pkg-tests", "pkgs"), f"unexpected race-proxy mode: {e}"
    if mode == "pkg-tests":
        assert e.get("pkg"), f"pkg-tests entry missing pkg: {e}"
        pkg_test_groups.setdefault(e["pkg"], []).append((e["shard"], e["total"]))
    else:
        other_entries.append((e["shard"], e["total"]))

required_split_pkgs = {
    "go.keploy.io/server/v3/pkg/agent/proxy",
    "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http",
    "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer",
}
assert required_split_pkgs.issubset(pkg_test_groups.keys()), \
    f"missing split packages in race-proxy matrix: {required_split_pkgs - set(pkg_test_groups.keys())}"

for p, pairs in pkg_test_groups.items():
    tots = {t for _, t in pairs}
    assert len(tots) == 1, f"inconsistent totals for {p}: {pairs}"
    t = next(iter(tots))
    assert t >= 2, f"split package {p} must have total >= 2, got {t}"
    assert sorted(s for s, _ in pairs) == list(range(t)), f"non-contiguous shards for {p}: {pairs}"

other_tots = {t for _, t in other_entries}
assert len(other_tots) == 1, f"inconsistent totals for other pkgs: {other_entries}"
ot = next(iter(other_tots))
assert ot >= 2, f"other pkgs must have total >= 2, got {ot}"
assert sorted(s for s, _ in other_entries) == list(range(ot)), f"non-contiguous other shards: {other_entries}"

rp_steps = [s for s in race_proxy.get("steps", []) if "go-test-shard.sh" in s.get("run", "") and "go-test-pkg-shard.sh" in s.get("run", "")]
assert len(rp_steps) == 1, "expected exactly one race-proxy step dispatching go-test-pkg-shard.sh and go-test-shard.sh"
rp_step = rp_steps[0]
assert "if" not in rp_step, "race-proxy test step must not carry a conditional if:"
assert not rp_step.get("continue-on-error"), "race-proxy test step must not set continue-on-error"
rp_run = rp_step["run"]
rp_lines = [ln.strip() for ln in rp_run.splitlines() if ln.strip() and not ln.strip().startswith("#")]
assert "set -euo pipefail" in rp_lines, "race-proxy step must enable set -euo pipefail"
assert 'bash "$GITHUB_WORKSPACE/.github/workflows/test_workflow_scripts/go-test-pkg-shard.sh" run --timeout 15m "${{ matrix.pkg }}" "${{ matrix.shard }}" "${{ matrix.total }}"' in rp_lines, \
    "race-proxy step must invoke go-test-pkg-shard.sh run --timeout 15m for pkg-tests"
assert 'go test -race -count=1 -timeout 15m "${pkgs[@]}"' in rp_lines, \
    "race-proxy step must invoke go test -race -count=1 -timeout 15m \"${pkgs[@]}\" for pkgs"

# The awk exclusion list in the pkgs branch must match pkg_test_groups 1-to-1.
excluded_pkgs = set(re.findall(r'\$0\s*==\s*"(go\.keploy\.io/server/v3/[^"]+)"', rp_run))
assert excluded_pkgs == set(pkg_test_groups.keys()), \
    f"race-proxy pkgs exclusion set {excluded_pkgs} != pkg-tests matrix set {set(pkg_test_groups.keys())}"

forbidden_flag_re = re.compile(r"(?:^|[\s'\"=])(?:-(?:test\.)?(?:run|skip|short)(?:$|[=\s'\"])|GOFLAGS)")
assert not forbidden_flag_re.search(rp_run), f"race-proxy step contains forbidden test filter or GOFLAGS: {rp_run}"
for env_map in (wf.get("env") or {}, race_proxy.get("env") or {}, rp_step.get("env") or {}):
    assert "GOFLAGS" not in env_map, "GOFLAGS must not be set on go-test / race-proxy"

# All required suites must be present across jobs
all_runs = "\n".join(s.get("run", "") for j in jobs.values() for s in j.get("steps", []))
required_snippets = [
    "go-test-shard.sh",
    "go-test-pkg-shard.sh",
    "KEPLOY_PROVEN=1 KEPLOY_LEARN_SET_EVERY_CACHE=1 go test -count=1 ./pkg/matcher/learn/",
    "KEPLOY_PROVEN=1 KEPLOY_LEARN_LAZY_EVERY_RAW=1 go test -count=1 ./pkg/matcher/learn/",
    "go test -race -count=1 -run '^Test(Tracker|Order)",
    "KEPLOY_LARGE_STREAM_MIB=256 go test -count=1 -timeout 20m -v",
    "KEPLOY_TEST_KCMP_REQUIRED=1 /tmp/utils.test",
    "KEPLOY_TEST_KCMP_REQUIRED=1 /tmp/http.test",
    "KEPLOY_TEST_CPU_HOLD=1 KEPLOY_TEST_POLICY_RESTORE_REQUIRED=1 /tmp/starvetest.test",
    "sudo /tmp/hooks-linux.test",
    "go list ./pkg/agent/proxy/... ./pkg/agent/netnames/... ./pkg/agent/routes/... ./pkg/agent/token/...",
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

# 7. Exact-once partition guard over REAL repo packages AND REAL Test|Fuzz|Example
#    functions across ALL 9 race-proxy shards (both pkg-tests and pkgs).
python3 - "$repo_root" "$shard_sh" "$pkg_shard_sh" "$wf_json" << 'PYEOF'
import json, os, re, subprocess, sys

repo_root, shard_sh, pkg_shard_sh, wf_json = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
wf = json.loads(wf_json)
rp_job = wf["jobs"]["race-proxy"]
rp_include = rp_job["strategy"]["matrix"]["include"]
rp_step = [s for s in rp_job["steps"] if "go-test-shard.sh" in s.get("run", "")][0]
m_list = re.search(r"go list\s+([^\n|]+?)\s*\|", rp_step["run"])
assert m_list, "could not parse go list subtrees from race-proxy step"
roots = [tok.removeprefix("./").removesuffix("/...") for tok in m_list.group(1).split()]
assert len(roots) >= 4, f"expected >= 4 race-proxy subtrees, got {roots}"
mod = "go.keploy.io/server/v3"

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
        syms = set()
        for fn in sorted(go_files):
            if not fn.endswith("_test.go"):
                continue
            with open(os.path.join(dirpath, fn), "r", encoding="utf-8") as fh:
                for m in sym_re.finditer(fh.read()):
                    name = m.group(1) or m.group(2) or m.group(3)
                    if name == "TestMain":
                        continue
                    syms.add(name)
        pkg_symbols[imp] = sorted(syms)

all_pkgs = sorted(pkg_symbols.keys())
assert len(all_pkgs) >= 30, f"expected >= 30 real race-proxy packages, got {len(all_pkgs)}"

split_pkg_totals = {}
other_total = 0
for e in rp_include:
    if e["mode"] == "pkg-tests":
        split_pkg_totals[e["pkg"]] = e["total"]
    else:
        other_total = e["total"]

other_pkgs = [p for p in all_pkgs if p not in split_pkg_totals]
other_input = "\n".join(other_pkgs) + "\n"

# 7a. Package-level exact-once coverage across split pkgs + other shards.
pkg_hits = {p: 0 for p in all_pkgs}
for p in split_pkg_totals:
    assert p in pkg_hits, f"split package {p} not found in repo"
    pkg_hits[p] += 1

other_shard_pkgs = {}
for s in range(other_total):
    res = subprocess.run(
        ["bash", shard_sh, "--stdin", str(s), str(other_total)],
        input=other_input, text=True, capture_output=True, check=True,
    )
    assigned = [ln.strip() for ln in res.stdout.splitlines() if ln.strip()]
    assert assigned, f"other shard {s}/{other_total} assigned zero packages"
    other_shard_pkgs[s] = set(assigned)
    for p in assigned:
        assert p not in split_pkg_totals, f"split package {p} leaked into other shard {s}"
        pkg_hits[p] += 1

bad_pkgs = [(p, c) for p, c in pkg_hits.items() if c != 1]
assert not bad_pkgs, f"packages not covered exactly once: {bad_pkgs}"

# 7b. syncMock and dynamicval (when present/simulated) land on distinct other shards.
sync_pkg = f"{mod}/pkg/agent/proxy/syncMock"
dyn_pkg = f"{mod}/pkg/agent/proxy/integrations/dynamicval"
sim_other = sorted(set(other_pkgs + [dyn_pkg]))
sim_input = "\n".join(sim_other) + "\n"
owners = {}
for s in range(other_total):
    res = subprocess.run(
        ["bash", shard_sh, "--stdin", str(s), str(other_total)],
        input=sim_input, text=True, capture_output=True, check=True,
    )
    assigned = set(ln.strip() for ln in res.stdout.splitlines() if ln.strip())
    for hp in (sync_pkg, dyn_pkg):
        if hp in assigned:
            assert hp not in owners, f"{hp} duplicated in other shards"
            owners[hp] = s
assert len(owners) == 2 and len(set(owners.values())) == 2, f"syncMock and dynamicval collided: {owners}"

# 7c. Future package automatically lands in exactly one other shard.
future_pkg = f"{mod}/pkg/agent/proxy/integrations/futureproto"
future_input = "\n".join(other_pkgs + [future_pkg]) + "\n"
future_owners = []
for s in range(other_total):
    res = subprocess.run(
        ["bash", shard_sh, "--stdin", str(s), str(other_total)],
        input=future_input, text=True, capture_output=True, check=True,
    )
    if future_pkg in res.stdout.splitlines():
        future_owners.append(s)
assert len(future_owners) == 1, f"future package assigned to {future_owners}"

# 7d. Test-level exact-once coverage AND anchored regex matching across ALL
#     real Test|Fuzz|Example symbols of every split package.
total_split_syms = 0
for pkg, nshards in sorted(split_pkg_totals.items()):
    syms = pkg_symbols[pkg]
    assert len(syms) >= 300, f"expected >= 300 symbols in {pkg}, got {len(syms)}"
    total_split_syms += len(syms)
    sym_input = "\n".join(syms) + "\n"
    plan_hits = {t: 0 for t in syms}
    regex_hits = {t: 0 for t in syms}
    shard_sets = {}
    for s in range(nshards):
        r_plan = subprocess.run(
            ["bash", pkg_shard_sh, "plan", "--list-stdin", pkg, str(s), str(nshards)],
            input=sym_input, text=True, capture_output=True, check=True,
        )
        assigned = [ln.strip() for ln in r_plan.stdout.splitlines() if ln.strip()]
        assert assigned, f"{pkg} shard {s}/{nshards} has zero tests"
        shard_sets[s] = set(assigned)
        for t in assigned:
            assert t in plan_hits, f"unexpected test {t} in {pkg} shard {s}"
            plan_hits[t] += 1

        r_pat = subprocess.run(
            ["bash", pkg_shard_sh, "patterns", "--list-stdin", pkg, str(s), str(nshards)],
            input=sym_input, text=True, capture_output=True, check=True,
        )
        pats = [ln.strip() for ln in r_pat.stdout.splitlines() if ln.strip()]
        assert pats, f"{pkg} shard {s}/{nshards} emitted zero patterns"
        for pat in pats:
            assert len(pat) <= 60000, f"{pkg} shard {s} pattern too long: {len(pat)}"
            assert pat.startswith("^(") and pat.endswith(")$"), f"unanchored pattern in {pkg} shard {s}"
            rx = re.compile(pat)
            for t in syms:
                if rx.search(t):
                    regex_hits[t] += 1

    bad_plan = [(t, c) for t, c in plan_hits.items() if c != 1]
    bad_rx = [(t, c) for t, c in regex_hits.items() if c != 1]
    assert not bad_plan, f"{pkg} plan hits != 1: {bad_plan[:10]}"
    assert not bad_rx, f"{pkg} regex hits != 1: {bad_rx[:10]}"

    # Future test automatically lands in exactly one shard.
    ft = "TestBrandNewFutureBehavior"
    ft_input = "\n".join(syms + [ft]) + "\n"
    ft_owners = []
    for s in range(nshards):
        r_ft = subprocess.run(
            ["bash", pkg_shard_sh, "plan", "--list-stdin", pkg, str(s), str(nshards)],
            input=ft_input, text=True, capture_output=True, check=True,
        )
        if ft in r_ft.stdout.splitlines():
            ft_owners.append(s)
    assert len(ft_owners) == 1, f"{pkg} future test landed in shards {ft_owners}"

    # Verify heaviest tests in each split package are separated across distinct shards.
    if pkg.endswith("/mysql/replayer"):
        t1 = "TestPass2Window_OneMillionMocks_DistributedAndGiantCohort"
        t2 = "TestPass2Window_LargeSuite_582Tests_126kMocks"
        s1 = [s for s, ts in shard_sets.items() if t1 in ts]
        s2 = [s for s, ts in shard_sets.items() if t2 in ts]
        assert len(s1) == 1 and len(s2) == 1 and s1[0] != s2[0], \
            f"mysql/replayer top-2 heavy tests collided: {t1}->{s1}, {t2}->{s2}"
    elif pkg.endswith("/integrations/http"):
        heavies = [
            "TestAnsweredCallsHoldNoBody",
            "TestAnswerStreaming_MatchesMainByteForByte",
            "TestSchemaMatchPicksWhatMainPicks",
        ]
        hshards = [[s for s, ts in shard_sets.items() if h in ts] for h in heavies]
        assert all(len(hs) == 1 for hs in hshards) and len({hs[0] for hs in hshards}) == 3, \
            f"http top-3 heavy tests did not land on 3 distinct shards: {list(zip(heavies, hshards))}"
        # Fuzz targets must be covered exactly once.
        for fz in ("FuzzRequestFraming", "FuzzResponseFraming", "FuzzStreamBodyPrint_MatchesDecodedHash"):
            assert plan_hits.get(fz) == 1 and regex_hits.get(fz) == 1, f"http fuzz target {fz} not covered once"
    elif pkg.endswith("/pkg/agent/proxy"):
        t1 = "TestNoParserLogsTheTrafficItRecordsOrReplays"
        t2 = "TestMySQLProbeBranchRoutesByShouldRecordViaSupervisor"
        s1 = [s for s, ts in shard_sets.items() if t1 in ts]
        s2 = [s for s, ts in shard_sets.items() if t2 in ts]
        assert len(s1) == 1 and len(s2) == 1 and s1[0] != s2[0], \
            f"proxy top-2 heavy tests collided: {t1}->{s1}, {t2}->{s2}"

assert total_split_syms >= 4000, f"expected >= 4000 symbols across split pkgs, got {total_split_syms}"
PYEOF
pass

if [ "$fails" -ne 0 ]; then
  echo "FAILED: $fails/$cases cases" >&2
  exit 1
fi
echo "PASS: all $cases go-test-shard, go-test-pkg-shard, and go-test.yaml checks succeeded"
