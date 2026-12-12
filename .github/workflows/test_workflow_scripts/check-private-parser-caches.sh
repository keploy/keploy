#!/usr/bin/env bash
# check-private-parser-caches.sh: fail-closed allowlist guard ensuring no
# workflow job (or reusable-workflow callee, local composite, or shared
# self-hosted runner) that can see private keploy/integrations code can write
# unverified data into GitHub Actions caches (which fork PRs can restore from
# refs/heads/main).
#
# Note on scope: static env/run/container checks in this script are best-effort
# defense-in-depth alongside the runtime verify_modcache and verify_zig_cache
# content/layout checks that gate every allowlisted actions/cache/save step.
#
# Uses PyYAML (yaml.safe_load) so anchors, flow/block styles, comments,
# and multi-line strings are parsed accurately.
#
#   bash .github/workflows/test_workflow_scripts/check-private-parser-caches.sh
#
# check-private-parser-caches.tests.sh exercises this guard against the
# real repository plus synthetic bypass/mutant repositories.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

python3 - <<'PY'
import os
import re
import subprocess
import sys
import yaml

ROOT = os.getcwd()
GUARD_PATH = ".github/workflows/test_workflow_scripts/check-private-parser-caches.sh"
GL_PATH = ".github/workflows/golangci-lint.yml"
IT_PATH = ".github/workflows/integrations-tests.yml"
ZIG_SAVE_WORKFLOWS = {
    ".github/workflows/release-linux-static.yml",
    ".github/workflows/release.yml",
}
SPP_PATH = ".github/actions/setup-private-parsers/action.yaml"

# Exact positive allowlist of third-party/first-party `uses:` action bases
# permitted inside a private (or shared-self-hosted-tainted) job or any local
# composite it transitively invokes. Anything outside this allowlist fails
# closed — audit the action for Actions cache writes before adding it here.
SAFE_ACTION_BASES = {
    "actions/checkout",
    "actions/upload-artifact",
    "actions/download-artifact",
    "actions/cache/restore",
    "webfactory/ssh-agent",
    "apple-actions/import-codesign-certs",
}

FORBIDDEN_ENV_KEYS = {
    "GOMODCACHE",
    "GOCACHE",
    "GOPATH",
    "GOENV",
    "GOFLAGS",
    "HOME",
    "XDG_CACHE_HOME",
}

PRIVATE_RE = re.compile(
    r"(INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE|keploy/integrations|keploy:integrations|setup-private-parsers)",
    re.IGNORECASE,
)
DYNAMIC_SECRET_RE = re.compile(
    r"(\bsecrets\s*\[|\btoJSON\s*\(\s*secrets\s*\))",
    re.IGNORECASE,
)
# Case-sensitive uppercase env assignment (POSIX/bash/sh/Windows) plus
# case-insensitive Windows PowerShell $env:VAR or GITHUB_ENV redirections.
FORBIDDEN_ENV_ASSIGN_RE = re.compile(
    r"(?:^|[\s;\"'`(])(GOMODCACHE|GOCACHE|GOPATH|GOENV|GOFLAGS|HOME|XDG_CACHE_HOME)\s*="
)
FORBIDDEN_PS_OR_GHENV_RE = re.compile(
    r"(?:\$env:\s*(GOMODCACHE|GOCACHE|GOPATH|GOENV|GOFLAGS|HOME|XDG_CACHE_HOME)\b"
    r"|GITHUB_ENV[^\n]*(GOMODCACHE|GOCACHE|GOPATH|GOENV|GOFLAGS|HOME|XDG_CACHE_HOME)\b"
    r"|\b(GOMODCACHE|GOCACHE|GOPATH|GOENV|GOFLAGS|HOME|XDG_CACHE_HOME)\b[^\n]*GITHUB_ENV)",
    re.IGNORECASE,
)
GO_ENV_WRITE_RE = re.compile(r"\bgo\s+env\s+-w\b", re.IGNORECASE)
GITHUB_PATH_FORBIDDEN_RE = re.compile(
    r"GITHUB_PATH[^\n]*(GOMODCACHE|GOCACHE|GOPATH|GOENV|GOFLAGS|HOME|XDG_CACHE_HOME)|(GOMODCACHE|GOCACHE|GOPATH|GOENV|GOFLAGS|HOME|XDG_CACHE_HOME)[^\n]*GITHUB_PATH",
    re.IGNORECASE,
)
ZIG_CACHE_INTO_ZIG_RE = re.compile(
    r"ZIG_GLOBAL_CACHE_DIR[^\n]*\.zig(?:/|\b|\"|'|\s|$)",
    re.IGNORECASE,
)


def load_yaml(rel_path: str, problems: list):
    full = os.path.join(ROOT, rel_path)
    try:
        with open(full, "r", encoding="utf-8") as fh:
            data = yaml.safe_load(fh)
    except Exception as exc:
        problems.append(f"{rel_path}: failed to load YAML: {exc}")
        return None
    if data is None:
        return {}
    if not isinstance(data, dict):
        problems.append(f"{rel_path}: expected top-level YAML mapping")
        return None
    return data


def collect_strings(obj, out):
    if isinstance(obj, str):
        out.append(obj)
    elif isinstance(obj, dict):
        for k, v in obj.items():
            collect_strings(k, out)
            collect_strings(v, out)
    elif isinstance(obj, list):
        for item in obj:
            collect_strings(item, out)


def has_private_signal(obj) -> bool:
    strs = []
    collect_strings(obj, strs)
    for s in strs:
        if PRIVATE_RE.search(s) or DYNAMIC_SECRET_RE.search(s):
            return True
    return False


def action_base(uses: str) -> str:
    s = (uses or "").strip()
    if "@" in s:
        s = s.split("@", 1)[0]
    return s.rstrip("/").lower()


def resolve_local_action(uses: str):
    s = (uses or "").strip()
    if not s.startswith("./"):
        return None
    rel = s[2:].rstrip("/")
    candidates = [rel]
    if "/.github/" in rel:
        candidates.append(rel[rel.index("/.github/") + 1:])
    for base_rel in candidates:
        for fname in ("action.yaml", "action.yml"):
            cand = os.path.join(base_rel, fname)
            if os.path.isfile(os.path.join(ROOT, cand)):
                return cand
    return rel + "/action.yml"


def resolve_local_workflow(uses: str):
    s = (uses or "").strip()
    if not s.startswith("./"):
        return None
    if "@" in s:
        s = s.split("@", 1)[0]
    return os.path.normpath(s[2:])


def is_literal_false(val) -> bool:
    if isinstance(val, bool):
        return val is False
    if isinstance(val, str):
        return val.strip().lower() == "false"
    return False


def is_literal_true(val) -> bool:
    if isinstance(val, bool):
        return val is True
    if isinstance(val, str):
        return val.strip().lower() == "true"
    return False


def unwrap_expr(val: str) -> str:
    s = (val or "").strip()
    if s.startswith("${{") and s.endswith("}}"):
        s = s[3:-2].strip()
    return s


def split_top_level_and(expr: str):
    """Split expr on top-level `&&` outside parentheses and quotes."""
    parts = []
    cur = []
    depth = 0
    in_sq = False
    i = 0
    n = len(expr)
    while i < n:
        ch = expr[i]
        if in_sq:
            cur.append(ch)
            if ch == "'":
                if i + 1 < n and expr[i + 1] == "'":
                    cur.append("'")
                    i += 2
                    continue
                in_sq = False
            i += 1
            continue
        if ch == "'":
            in_sq = True
            cur.append(ch)
            i += 1
        elif ch == "(":
            depth += 1
            cur.append(ch)
            i += 1
        elif ch == ")":
            depth = max(0, depth - 1)
            cur.append(ch)
            i += 1
        elif depth == 0 and ch == "&" and i + 1 < n and expr[i + 1] == "&":
            parts.append("".join(cur).strip())
            cur = []
            i += 2
        else:
            cur.append(ch)
            i += 1
    parts.append("".join(cur).strip())
    return parts


def has_top_level_conjunct(raw_if: str, want_token: str) -> bool:
    """True iff want_token is an unconditional top-level && conjunct (not
    weakened by a top-level || or parenthesized || bypass)."""
    expr = unwrap_expr(raw_if)
    if not expr:
        return False
    # Reject any top-level || outside parentheses (which would bypass the conjunct).
    depth = 0
    in_sq = False
    i = 0
    while i < len(expr):
        ch = expr[i]
        if in_sq:
            if ch == "'":
                if i + 1 < len(expr) and expr[i + 1] == "'":
                    i += 2
                    continue
                in_sq = False
            i += 1
            continue
        if ch == "'":
            in_sq = True
        elif ch == "(":
            depth += 1
        elif ch == ")":
            depth = max(0, depth - 1)
        elif depth == 0 and ch == "|" and i + 1 < len(expr) and expr[i + 1] == "|":
            return False
        i += 1
    conjuncts = split_top_level_and(expr)
    return any(c == want_token for c in conjuncts)


def expr_has_literal_false_conjunct(raw_if) -> bool:
    if is_literal_false(raw_if):
        return True
    if not isinstance(raw_if, str):
        return False
    expr = unwrap_expr(raw_if)
    for c in split_top_level_and(expr):
        if c.strip("() ").lower() == "false":
            return True
    return False


def expand_local_composites(steps, problems, origin_label, visited=None):
    """Yield (source_path, step_idx, step_dict, in_composite) for all steps
    and transitively for any local composite actions they invoke."""
    if visited is None:
        visited = set()
    for idx, st in enumerate(steps or []):
        if not isinstance(st, dict):
            continue
        yield (origin_label, idx, st, False)
        uses = str(st.get("uses") or "").strip()
        if uses.startswith("./"):
            act_path = resolve_local_action(uses)
            if not act_path or not os.path.isfile(os.path.join(ROOT, act_path)):
                problems.append(f"{origin_label}: local action {uses!r} not found at {act_path}")
                continue
            if act_path in visited:
                continue
            visited.add(act_path)
            act_doc = load_yaml(act_path, problems)
            if act_doc is None:
                continue
            runs = act_doc.get("runs") if isinstance(act_doc.get("runs"), dict) else {}
            using_kind = str(runs.get("using", "")).strip()
            if using_kind != "composite":
                problems.append(
                    f"{origin_label}: local action {uses!r} ({act_path}) uses {using_kind!r}, not 'composite'; cannot statically audit"
                )
                continue
            act_steps = runs.get("steps") or []
            for c_src, c_idx, c_st, _ in expand_local_composites(act_steps, problems, act_path, visited):
                yield (c_src, c_idx, c_st, True)


def extract_self_hosted_labels(runs_on):
    if isinstance(runs_on, str):
        labels = {runs_on.strip().lower()}
    elif isinstance(runs_on, list):
        labels = {str(x).strip().lower() for x in runs_on if str(x).strip()}
    else:
        return None
    if "self-hosted" in labels:
        return frozenset(labels)
    return None


def check_forbidden_env_map(env_obj, label, problems):
    if not isinstance(env_obj, dict):
        return
    for k, v in env_obj.items():
        ku = str(k).strip().upper()
        if ku in FORBIDDEN_ENV_KEYS:
            problems.append(
                f"{label}: env key {k!r} redirects Go/cache paths in a private job and is forbidden"
            )
        if ku == "ZIG_GLOBAL_CACHE_DIR" and ".zig" in str(v):
            problems.append(
                f"{label}: ZIG_GLOBAL_CACHE_DIR ({v!r}) must not point inside '.zig'"
            )


def check_forbidden_run_script(run_text: str, label: str, problems: list):
    if not run_text:
        return
    for lineno, line in enumerate(run_text.splitlines(), 1):
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        m = FORBIDDEN_ENV_ASSIGN_RE.search(line)
        if m:
            problems.append(
                f"{label} (run line {lineno}): sets forbidden cache/home variable {m.group(1)} in a private job"
            )
        elif FORBIDDEN_PS_OR_GHENV_RE.search(line):
            problems.append(
                f"{label} (run line {lineno}): redirects forbidden cache/home variable via PowerShell env or GITHUB_ENV in a private job"
            )
        if GO_ENV_WRITE_RE.search(line):
            problems.append(
                f"{label} (run line {lineno}): 'go env -w' is forbidden in a private job"
            )
        if GITHUB_PATH_FORBIDDEN_RE.search(line):
            problems.append(
                f"{label} (run line {lineno}): writing cache/home variable via GITHUB_PATH is forbidden in a private job"
            )
        if ZIG_CACHE_INTO_ZIG_RE.search(line):
            problems.append(
                f"{label} (run line {lineno}): ZIG_GLOBAL_CACHE_DIR must not point inside '.zig'"
            )


def validate_gl_toggle(steps):
    """Verify golangci-lint.yml has one valid private_parsers step and return its index (or None)."""
    pp_indices = [
        i for i, st in enumerate(steps)
        if isinstance(st, dict) and str(st.get("id") or "").strip() == "private_parsers"
    ]
    if len(pp_indices) != 1:
        return None, f"expected exactly one step with id: private_parsers, got {len(pp_indices)}"
    idx = pp_indices[0]
    st = steps[idx]
    env = st.get("env") if isinstance(st.get("env"), dict) else {}
    run_s = str(st.get("run") or "")
    if str(env.get("EVENT_NAME", "")).strip() != "${{ github.event_name }}":
        return None, "private_parsers step must bind EVENT_NAME to ${{ github.event_name }}"
    if "github.event.pull_request.head.repo.fork" not in str(env.get("IS_FORK", "")):
        return None, "private_parsers step must bind IS_FORK to github.event.pull_request.head.repo.fork"
    if str(env.get("REF", "")).strip() != "${{ github.ref }}":
        return None, "private_parsers step must bind REF to ${{ github.ref }}"
    if "enabled=true" not in run_s or "enabled=false" not in run_s or "refs/heads/main" not in run_s:
        return None, "private_parsers step must compute enabled=true/false for internal PRs and refs/heads/main"
    if st.get("if") is not None:
        return None, "private_parsers step must run unconditionally (no if:)"
    return idx, None


def validate_integrations_save(rel, jname, steps, save_idx, save_st, problems):
    with_map = save_st.get("with") if isinstance(save_st.get("with"), dict) else {}
    path_val = str(with_map.get("path") or "").strip()
    if rel != IT_PATH or path_val != "~/go/pkg/mod":
        problems.append(
            f"{rel} (job {jname} step #{save_idx}): actions/cache/save on path {path_val!r} is not allowlisted "
            f"(only {IT_PATH} '~/go/pkg/mod' or release workflows '.zig'; see {GUARD_PATH})"
        )
        return
    verify_indices = [
        i for i, st in enumerate(steps)
        if isinstance(st, dict) and str(st.get("id") or "").strip() == "verify_modcache"
    ]
    if len(verify_indices) != 1 or verify_indices[0] != save_idx - 1:
        problems.append(
            f"{rel} (job {jname}): Save the Go module cache requires id: verify_modcache immediately before it (step #{save_idx - 1})"
        )
        return
    v_st = steps[verify_indices[0]]
    if v_st.get("continue-on-error") is True or str(v_st.get("continue-on-error") or "").strip().lower() == "true":
        problems.append(
            f"{rel} (job {jname}): verify_modcache must not set continue-on-error: true"
        )
    v_if = str(v_st.get("if") or "").strip()
    if (
        expr_has_literal_false_conjunct(v_st.get("if"))
        or not has_top_level_conjunct(v_if, "github.ref == 'refs/heads/main'")
        or not has_top_level_conjunct(v_if, "!cancelled()")
    ):
        problems.append(
            f"{rel} (job {jname}): verify_modcache if: must run for main cache-save path without false/|| bypass (got {v_if!r})"
        )
    v_run = str(v_st.get("run") or "")
    for needle, desc in (
        ("keploy/integrations", "private module path check"),
        ("keploy:integrations", "SSH keploy:integrations VCS check"),
        ("cache/vcs", "cache/vcs/*.info check"),
        ("go env GOCACHE", "GOCACHE isolation check"),
        ("go env GOMODCACHE", "GOMODCACHE identity check"),
        ("grep -r", "content scan of moddir"),
        ("keploy[/:]integrations", "case-insensitive path/SSH content scan"),
        ("exit 1", "fail-closed exit 1"),
    ):
        if needle not in v_run:
            problems.append(
                f"{rel} (job {jname}): verify_modcache missing {desc} ({needle!r})"
            )
    if re.search(r"find[^\n]*(\|\|\s*(true|:)|2>/dev/null)", v_run) or "< <(" in v_run:
        problems.append(
            f"{rel} (job {jname}): verify_modcache must not swallow find errors via 2>/dev/null, || true/:, or process substitution"
        )
    save_if = str(save_st.get("if") or "")
    # Note: integrations-tests.workflows.tests.sh also evaluates this boolean
    # expression across event/outcome matrices; the guard independently forbids
    # any || disjunction weakening steps.verify_modcache.outcome == 'success'.
    if not has_top_level_conjunct(save_if, "steps.verify_modcache.outcome == 'success'"):
        problems.append(
            f"{rel} (job {jname}): Save the Go module cache if: must unconditionally require steps.verify_modcache.outcome == 'success' (got {save_if!r})"
        )


def validate_zig_save(rel, jname, steps, save_idx, save_st, problems, wf_doc=None, job_doc=None):
    with_map = save_st.get("with") if isinstance(save_st.get("with"), dict) else {}
    path_val = str(with_map.get("path") or "").strip()
    if rel not in ZIG_SAVE_WORKFLOWS or path_val != ".zig":
        problems.append(
            f"{rel} (job {jname} step #{save_idx}): actions/cache/save on path {path_val!r} is not allowlisted (see {GUARD_PATH})"
        )
        return
    if wf_doc is not None and has_private_signal(wf_doc.get("env")):
        problems.append(
            f"{rel} (job {jname}): Save zig cache (step #{save_idx}) is forbidden when workflow env carries a private signal"
        )
    if job_doc is not None and has_private_signal(job_doc.get("env")):
        problems.append(
            f"{rel} (job {jname}): Save zig cache (step #{save_idx}) is forbidden when job env carries a private signal"
        )
    # Must sit before any step (including expanded local composites) carrying a
    # private signal so private code cannot enter the runner before .zig is
    # saved. The immediately preceding verify_zig_cache step (validated below)
    # is excluded only for its grep/find pattern literal; it must not invoke
    # actions or reference secrets.
    for i, st in enumerate(steps):
        if not isinstance(st, dict) or i >= save_idx:
            continue
        if i == save_idx - 1 and str(st.get("id") or "").strip() == "verify_zig_cache":
            if st.get("uses") or re.search(r"\bsecrets\b", str(st), re.IGNORECASE):
                problems.append(
                    f"{rel} (job {jname}): verify_zig_cache (step #{i}) must not use actions or secrets"
                )
            continue
        for c_src, _c_idx, c_st, _in_c in expand_local_composites([st], problems, f"{rel} (job {jname})"):
            if has_private_signal(c_st):
                problems.append(
                    f"{rel} (job {jname}): Save zig cache (step #{save_idx}) must run before private step #{i} ({c_src})"
                )
                break
    verify_indices = [
        i for i, st in enumerate(steps)
        if isinstance(st, dict) and str(st.get("id") or "").strip() == "verify_zig_cache"
    ]
    if len(verify_indices) != 1 or verify_indices[0] != save_idx - 1:
        problems.append(
            f"{rel} (job {jname}): Save zig cache requires id: verify_zig_cache immediately before it (step #{save_idx - 1})"
        )
        return
    v_st = steps[verify_indices[0]]
    if expr_has_literal_false_conjunct(v_st.get("if")):
        problems.append(
            f"{rel} (job {jname}): verify_zig_cache if: must not be disabled (got {v_st.get('if')!r})"
        )
    v_run = str(v_st.get("run") or "")
    for needle, desc in (
        ("! -name zig", "top-level zig-only check"),
        ("keploy/integrations", "private path check"),
        ("grep -r -a -i -l -E", "content scan across .zig"),
        ("keploy[/:]integrations", "case-insensitive private content pattern"),
        ("exit 1", "fail-closed exit"),
    ):
        if needle not in v_run:
            problems.append(
                f"{rel} (job {jname}): verify_zig_cache missing {desc} ({needle!r})"
            )
    if re.search(r"find[^\n]*(\|\|\s*(true|:)|2>/dev/null)", v_run) or "< <(" in v_run:
        problems.append(
            f"{rel} (job {jname}): verify_zig_cache must not swallow find errors via 2>/dev/null, || true/:, or process substitution"
        )
    save_if = str(save_st.get("if") or "")
    if not has_top_level_conjunct(save_if, "steps.verify_zig_cache.outcome == 'success'"):
        problems.append(
            f"{rel} (job {jname}): Save zig cache if: must unconditionally require steps.verify_zig_cache.outcome == 'success' (got {save_if!r})"
        )


def audit_private_step(rel, jname, steps, src, idx, st, in_comp, gl_pp_idx, problems, wf_doc=None, job_doc=None):
    step_label = f"{src} (step #{idx})"
    check_forbidden_env_map(st.get("env"), step_label, problems)
    check_forbidden_run_script(str(st.get("run") or ""), step_label, problems)

    uses = str(st.get("uses") or "").strip()
    if not uses or uses.startswith("./"):
        return
    base = action_base(uses)
    with_map = st.get("with") if isinstance(st.get("with"), dict) else {}

    if base in SAFE_ACTION_BASES:
        return

    if base == "actions/setup-go":
        cache_val = with_map.get("cache")
        if is_literal_false(cache_val):
            return
        if (
            not in_comp
            and rel == GL_PATH
            and jname == "golangci"
            and gl_pp_idx is not None
            and gl_pp_idx < idx
            and str(cache_val or "").strip() == "${{ steps.private_parsers.outputs.enabled != 'true' }}"
        ):
            return
        problems.append(
            f"{step_label}: actions/setup-go in a private job/composite must set literal `cache: false` "
            f"(or in {GL_PATH} be gated on an earlier id: private_parsers step), got {cache_val!r}"
        )
        return

    if base == "golangci/golangci-lint-action":
        skip_c = with_map.get("skip-cache")
        skip_s = with_map.get("skip-save-cache")
        if is_literal_true(skip_c) or is_literal_true(skip_s):
            return
        if (
            not in_comp
            and rel == GL_PATH
            and jname == "golangci"
            and gl_pp_idx is not None
            and gl_pp_idx < idx
            and (
                str(skip_c or "").strip() == "${{ steps.private_parsers.outputs.enabled == 'true' }}"
                or str(skip_s or "").strip() == "${{ steps.private_parsers.outputs.enabled == 'true' }}"
            )
        ):
            return
        problems.append(
            f"{step_label}: golangci-lint-action in a private job must disable cache saving "
            f"(skip-save-cache or skip-cache), got skip-cache={skip_c!r} skip-save-cache={skip_s!r}"
        )
        return

    if base == "actions/cache/save" and not in_comp:
        path_val = str(with_map.get("path") or "").strip()
        if rel == IT_PATH and path_val == "~/go/pkg/mod":
            validate_integrations_save(rel, jname, steps, idx, st, problems)
            return
        if rel in ZIG_SAVE_WORKFLOWS and path_val == ".zig":
            validate_zig_save(rel, jname, steps, idx, st, problems, wf_doc=wf_doc, job_doc=job_doc)
            return
        problems.append(
            f"{step_label}: actions/cache/save (path={path_val!r}) is not allowlisted in a private job (audit {GUARD_PATH})"
        )
        return

    # Fail closed on every unrecognized action (forks, remote composites,
    # actions/cache post-save, docker/build-push-action, runs-on/cache, etc.).
    problems.append(
        f"{step_label}: action {uses!r} is not on the private-job allowlist in {GUARD_PATH}; "
        f"audit it for GitHub Actions cache writes before allowlisting"
    )


problems = []

files = subprocess.check_output(
    ["git", "ls-files", "-z", "--", ":(glob).github/**/*.yml", ":(glob).github/**/*.yaml"],
    text=False,
).split(b"\x00")
files = [f.decode("utf-8") for f in files if f]

# 1. setup-private-parsers composite must exist and obey the strict allowlist standalone.
if SPP_PATH not in files:
    problems.append(f"{SPP_PATH}: missing composite action")
else:
    spp_doc = load_yaml(SPP_PATH, problems)
    if spp_doc is not None:
        spp_steps = (spp_doc.get("runs") or {}).get("steps") or []
        saw_setup_go = False
        for src, idx, st, in_comp in expand_local_composites(spp_steps, problems, SPP_PATH):
            if action_base(str(st.get("uses") or "")) == "actions/setup-go":
                saw_setup_go = True
            audit_private_step(SPP_PATH, "setup-private-parsers", spp_steps, src, idx, st, True, None, problems)
        if not saw_setup_go:
            problems.append(f"{SPP_PATH}: expected an actions/setup-go step with cache: false")

# 2. Load all workflows under .github/workflows/
wf_files = sorted(f for f in files if f.startswith(".github/workflows/"))
wf_docs = {}
for rel in wf_files:
    doc = load_yaml(rel, problems)
    if doc is not None:
        wf_docs[rel] = doc

# 3. Compute the complete transitive set of private jobs:
#    - direct private signal anywhere in workflow env, whole job mapping
#      (env/secrets/with/steps/strategy/matrix/container/services/defaults),
#      secrets: inherit, dynamic secrets[...], toJSON(secrets), or any local
#      composite transitively invoked by the job;
#    - transitive reusable-workflow callers/callees (unreadable local callee =
#      fail closed; remote reusable workflow in a private job = fail closed);
#    - any job sharing a self-hosted runner label set with a private job.
private_jobs = set()  # (rel, jname)
reusable_edges = []   # (caller_rel, caller_jname, callee_uses, caller_inherits_secrets)

for rel, wf_doc in wf_docs.items():
    wf_env = wf_doc.get("env")
    jobs = wf_doc.get("jobs") if isinstance(wf_doc.get("jobs"), dict) else {}
    for jname, job_doc in jobs.items():
        if not isinstance(job_doc, dict):
            continue
        origin = f"{rel} (job {jname})"
        direct = False
        if has_private_signal(wf_env) or has_private_signal(job_doc):
            direct = True
        sec = job_doc.get("secrets")
        inherits_secrets = isinstance(sec, str) and sec.strip().lower() == "inherit"
        if inherits_secrets:
            direct = True
        for _, _, st, _ in expand_local_composites(job_doc.get("steps") or [], problems, origin):
            if has_private_signal(st):
                direct = True
        if direct:
            private_jobs.add((rel, jname))
        juses = str(job_doc.get("uses") or "").strip()
        if juses:
            reusable_edges.append((rel, jname, juses, inherits_secrets))

# Propagate private-ness transitively across reusable workflows.
changed = True
reported_reusable_errors = set()
while changed:
    changed = False
    for caller_rel, caller_jname, juses, inherits_secrets in reusable_edges:
        caller_key = (caller_rel, caller_jname)
        caller_priv = caller_key in private_jobs or inherits_secrets
        if juses.startswith("./"):
            callee_rel = resolve_local_workflow(juses)
            if callee_rel not in wf_docs:
                err_key = (caller_rel, caller_jname, juses)
                if err_key not in reported_reusable_errors:
                    reported_reusable_errors.add(err_key)
                    problems.append(
                        f"{caller_rel} (job {caller_jname}): local reusable workflow {juses!r} ({callee_rel}) not found or unreadable; failing closed"
                    )
                if caller_key not in private_jobs:
                    private_jobs.add(caller_key)
                    changed = True
                continue
            callee_jobs = wf_docs[callee_rel].get("jobs")
            if not isinstance(callee_jobs, dict):
                continue
            callee_keys = [(callee_rel, cj) for cj, cd in callee_jobs.items() if isinstance(cd, dict)]
            callee_has_priv = any(ck in private_jobs for ck in callee_keys)
            if caller_priv:
                for ck in callee_keys:
                    if ck not in private_jobs:
                        private_jobs.add(ck)
                        changed = True
            if callee_has_priv and caller_key not in private_jobs:
                private_jobs.add(caller_key)
                changed = True
        elif caller_priv:
            err_key = (caller_rel, caller_jname, juses)
            if err_key not in reported_reusable_errors:
                reported_reusable_errors.add(err_key)
                problems.append(
                    f"{caller_rel} (job {caller_jname}): private job calls remote reusable workflow {juses!r}; cannot audit callee"
                )

# Propagate host taint across shared self-hosted runner label sets (persistent
# runner caches can carry keploy/integrations into another job on the same host).
private_self_hosted_labels = set()
for rel, jname in private_jobs:
    job_doc = (wf_docs[rel].get("jobs") or {}).get(jname) or {}
    labels = extract_self_hosted_labels(job_doc.get("runs-on"))
    if labels is not None:
        private_self_hosted_labels.add(labels)

if private_self_hosted_labels:
    for rel, wf_doc in wf_docs.items():
        jobs = wf_doc.get("jobs") if isinstance(wf_doc.get("jobs"), dict) else {}
        for jname, job_doc in jobs.items():
            if not isinstance(job_doc, dict) or (rel, jname) in private_jobs:
                continue
            labels = extract_self_hosted_labels(job_doc.get("runs-on"))
            if labels is not None and any(labels <= pl or pl <= labels for pl in private_self_hosted_labels):
                private_jobs.add((rel, jname))

# 4. Audit every private / host-tainted job against the strict positive allowlist.
for rel, jname in sorted(private_jobs):
    wf_doc = wf_docs[rel]
    job_doc = (wf_doc.get("jobs") or {}).get(jname) or {}
    origin = f"{rel} (job {jname})"
    check_forbidden_env_map(wf_doc.get("env"), f"{rel} (workflow env)", problems)
    check_forbidden_env_map(job_doc.get("env"), origin, problems)

    steps = job_doc.get("steps") or []
    gl_pp_idx = None
    if rel == GL_PATH and jname == "golangci":
        gl_pp_idx, err = validate_gl_toggle(steps)
        if err:
            problems.append(f"{rel}: {err}")

    for src, idx, st, in_comp in expand_local_composites(steps, problems, origin):
        audit_private_step(rel, jname, steps, src, idx, st, in_comp, gl_pp_idx, problems, wf_doc=wf_doc, job_doc=job_doc)

# 5. golangci-lint.yml structural checks (#5566 nits + single-source condition)
if GL_PATH in wf_docs:
    gl_doc = wf_docs[GL_PATH]
    on_block = gl_doc.get("on", gl_doc.get(True))
    if isinstance(on_block, dict):
        push_block = on_block.get("push")
        if isinstance(push_block, dict):
            branches = push_block.get("branches") or []
            if any(str(b).strip() == "master" for b in branches):
                problems.append(f"{GL_PATH}: on.push.branches must not list dead branch 'master'")

    gl_job = (gl_doc.get("jobs") or {}).get("golangci")
    if not isinstance(gl_job, dict):
        problems.append(f"{GL_PATH}: missing job 'golangci'")
    else:
        steps = gl_job.get("steps") or []
        for idx, st in enumerate(steps):
            if not isinstance(st, dict):
                continue
            if str(st.get("id") or "").strip() == "private_parsers":
                continue
            raw_strs = []
            collect_strings(st, raw_strs)
            if any("head.repo.fork" in s for s in raw_strs):
                problems.append(
                    f"{GL_PATH} (step #{idx} {st.get('name') or st.get('uses')!r}): duplicates head.repo.fork instead of using steps.private_parsers.outputs.enabled"
                )
        for want_name in ("Add Private Parsers", "Configure Git to use SSH", "Check for Deprecated Dependencies"):
            found = [st for st in steps if isinstance(st, dict) and st.get("name") == want_name]
            if not found:
                problems.append(f"{GL_PATH}: missing step {want_name!r}")
            elif str(found[0].get("if") or "").strip() != "${{ steps.private_parsers.outputs.enabled == 'true' }}":
                problems.append(
                    f"{GL_PATH}: step {want_name!r} if: must be `${{{{ steps.private_parsers.outputs.enabled == 'true' }}}}`, got {found[0].get('if')!r}"
                )
        all_runs = "\n".join(str(st.get("run") or "") for st in steps if isinstance(st, dict))
        for script in ("check-private-parser-caches.tests.sh", "check-private-parser-caches.sh"):
            if script not in all_runs:
                problems.append(f"{GL_PATH}: must invoke {script}")

if problems:
    for p in problems:
        print(f"::error::{p}", file=sys.stderr)
    print(f"private-parser cache check FAILED ({len(problems)} issue(s))", file=sys.stderr)
    sys.exit(1)

print("private-parser cache check: ok")
PY
