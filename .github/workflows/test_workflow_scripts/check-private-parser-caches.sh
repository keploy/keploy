#!/usr/bin/env bash
# check-private-parser-caches.sh: no workflow or action that fetches the
# private keploy/integrations module may save Go module, Go build, or
# golangci-lint caches into GitHub Actions caches (which fork PRs can
# restore from refs/heads/main).
#
# Specifically:
#   1. .github/actions/setup-private-parsers/action.yaml must set
#      `cache: false` on every actions/setup-go step and must never call
#      actions/cache@* or actions/cache/save@* (only read-only
#      actions/cache/restore@* is allowed).
#   2. Any workflow job that invokes setup-private-parsers, uses
#      secrets.INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE, or checks out /
#      fetches keploy/integrations must:
#      - set `cache: false` (or gate `cache:` on the negated single-source
#        `steps.private_parsers.outputs.enabled != 'true'` expression) on
#        every actions/setup-go step (never omitted, since setup-go@v6
#        defaults cache to true);
#      - disable cache saving (`skip-save-cache:` or `skip-cache:`) on
#        every golangci/golangci-lint-action step when private parsers run;
#      - never call actions/cache@* or actions/cache/save@* on Go module,
#        build, or lint cache paths (go/pkg/mod, GOMODCACHE, GOCACHE,
#        go-build, golangci-lint) unless the immediately preceding step
#        verifies and purges any keploy/integrations entry before saving.
#   3. .github/workflows/golangci-lint.yml must not carry the dead
#      `master` branch trigger and must compute the private-parsers
#      condition ONCE (`id: private_parsers`) so setup-go cache, private
#      parser setup, SSH config, golangci-lint cache-save skip, and
#      deprecated-dep checks cannot drift.
#
#   bash .github/workflows/test_workflow_scripts/check-private-parser-caches.sh
#
# check-private-parser-caches.tests.sh runs this check on synthetic git
# repositories covering each violation and the clean baseline.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

python3 - <<'PY'
import os
import re
import subprocess
import sys

def strip_comment(line: str) -> str:
    in_sq = False
    in_dq = False
    for i, ch in enumerate(line):
        if ch == "'" and not in_dq:
            in_sq = not in_sq
        elif ch == '"' and not in_sq:
            in_dq = not in_dq
        elif ch == "#" and not in_sq and not in_dq:
            if i == 0 or line[i - 1].isspace():
                return line[:i]
    return line

def unquote(val: str) -> str:
    v = val.strip()
    if len(v) >= 2 and ((v[0] == "'" and v[-1] == "'") or (v[0] == '"' and v[-1] == '"')):
        return v[1:-1]
    return v

def parse_flow_map(text: str) -> dict:
    # Parses simple single-line YAML flow maps such as `{ cache: true, go-version-file: go.mod }`
    inner = text.strip()
    if not (inner.startswith("{") and inner.endswith("}")):
        return {}
    inner = inner[1:-1].strip()
    out = {}
    if not inner:
        return out
    parts = []
    buf = []
    in_sq = False
    in_dq = False
    depth = 0
    for ch in inner:
        if ch == "'" and not in_dq:
            in_sq = not in_sq
        elif ch == '"' and not in_sq:
            in_dq = not in_dq
        elif not in_sq and not in_dq:
            if ch in "{[":
                depth += 1
            elif ch in "}]":
                depth = max(0, depth - 1)
            elif ch == "," and depth == 0:
                parts.append("".join(buf))
                buf = []
                continue
        buf.append(ch)
    if buf:
        parts.append("".join(buf))
    for p in parts:
        if ":" in p:
            k, v = p.split(":", 1)
            out[unquote(k)] = unquote(v)
    return out

def parse_steps_from_block(lines_with_no):
    """Parse YAML sequence of step mappings from lines_with_no = [(lineno, raw_line), ...]."""
    steps = []
    # Find minimum indent of `- ` items
    step_indent = None
    for _, raw in lines_with_no:
        s = strip_comment(raw).rstrip()
        if not s.strip():
            continue
        m = re.match(r"^(\s*)-\s+(.*)$", s)
        if m:
            ind = len(m.group(1))
            if step_indent is None or ind < step_indent:
                step_indent = ind
    if step_indent is None:
        return steps

    # Split into step chunks
    chunks = []
    cur = None
    for lineno, raw in lines_with_no:
        s = strip_comment(raw).rstrip()
        m = re.match(r"^(\s*)-\s+(.*)$", s)
        if m and len(m.group(1)) == step_indent:
            if cur is not None:
                chunks.append(cur)
            cur = [(lineno, raw)]
        elif cur is not None:
            cur.append((lineno, raw))
    if cur is not None:
        chunks.append(cur)

    for chunk in chunks:
        step = {
            "lineno": chunk[0][0],
            "name": "",
            "id": "",
            "if": "",
            "uses": "",
            "with": {},
            "run": "",
            "raw": "\n".join(strip_comment(r) for _, r in chunk),
        }
        # Normalize first line `- key: val` as indented `  key: val`
        norm = []
        first_ln, first_raw = chunk[0]
        first_s = strip_comment(first_raw).rstrip()
        m0 = re.match(r"^(\s*)-\s+(.*)$", first_s)
        key_indent = len(m0.group(1)) + 2
        norm.append((first_ln, " " * key_indent + m0.group(2), first_raw))
        for ln, r in chunk[1:]:
            norm.append((ln, strip_comment(r).rstrip(), r))

        i = 0
        while i < len(norm):
            ln, s, raw_orig = norm[i]
            if not s.strip():
                i += 1
                continue
            ind = len(s) - len(s.lstrip(" "))
            if ind != key_indent:
                i += 1
                continue
            km = re.match(r"^\s*([A-Za-z0-9_-]+)\s*:\s*(.*)$", s)
            if not km:
                i += 1
                continue
            k = km.group(1)
            v = km.group(2).strip()
            if k in ("name", "id", "if", "uses"):
                step[k] = unquote(v)
                i += 1
            elif k == "run":
                if v in ("|", "|-", "|+", ">", ">-", ">+"):
                    i += 1
                    buf = []
                    while i < len(norm):
                        _, rs, rraw = norm[i]
                        if not rraw.strip():
                            buf.append("")
                            i += 1
                            continue
                        rind = len(rraw) - len(rraw.lstrip(" "))
                        if rind <= key_indent:
                            break
                        buf.append(rraw)
                        i += 1
                    step["run"] = "\n".join(buf)
                else:
                    step["run"] = unquote(v)
                    i += 1
            elif k == "with":
                if v.startswith("{"):
                    step["with"].update(parse_flow_map(v))
                    i += 1
                else:
                    i += 1
                    sub_indent = None
                    while i < len(norm):
                        _, ws, wraw = norm[i]
                        if not ws.strip():
                            i += 1
                            continue
                        wind = len(ws) - len(ws.lstrip(" "))
                        if wind <= key_indent:
                            break
                        if sub_indent is None:
                            sub_indent = wind
                        if wind == sub_indent:
                            wm = re.match(r"^\s*([A-Za-z0-9_-]+)\s*:\s*(.*)$", ws)
                            if wm:
                                wk = wm.group(1)
                                wv = wm.group(2).strip()
                                if wv in ("|", "|-", "|+", ">", ">-", ">+"):
                                    i += 1
                                    wbuf = []
                                    while i < len(norm):
                                        _, bs, braw = norm[i]
                                        if not braw.strip():
                                            wbuf.append("")
                                            i += 1
                                            continue
                                        bind = len(braw) - len(braw.lstrip(" "))
                                        if bind <= sub_indent:
                                            break
                                        wbuf.append(bs.strip())
                                        i += 1
                                    step["with"][wk] = "\n".join(wbuf)
                                    continue
                                else:
                                    step["with"][wk] = unquote(wv)
                        i += 1
            else:
                i += 1
        steps.append(step)
    return steps

def parse_workflow_jobs(text: str):
    """Return dict job_name -> {'lineno': int, 'raw': str, 'steps': [...]}."""
    lines = [(idx + 1, ln) for idx, ln in enumerate(text.splitlines())]
    jobs_idx = None
    for idx, (_, ln) in enumerate(lines):
        s = strip_comment(ln).rstrip()
        if re.match(r"^jobs\s*:\s*$", s):
            jobs_idx = idx
            break
    if jobs_idx is None:
        return {}

    # Collect lines belonging to top-level jobs:
    job_lines = []
    for idx in range(jobs_idx + 1, len(lines)):
        _, ln = lines[idx]
        s = strip_comment(ln).rstrip()
        if s and not s[0].isspace():
            break
        job_lines.append(lines[idx])

    # Determine job key indent
    job_indent = None
    for _, ln in job_lines:
        s = strip_comment(ln).rstrip()
        if not s.strip():
            continue
        job_indent = len(s) - len(s.lstrip(" "))
        break
    if job_indent is None:
        return {}

    jobs = {}
    cur_name = None
    cur_block = []
    for item in job_lines:
        lineno, ln = item
        s = strip_comment(ln).rstrip()
        if s.strip():
            ind = len(s) - len(s.lstrip(" "))
            if ind == job_indent:
                jm = re.match(r"^\s*([A-Za-z0-9_-]+)\s*:\s*$", s)
                if jm:
                    if cur_name is not None:
                        jobs[cur_name] = cur_block
                    cur_name = jm.group(1)
                    cur_block = [item]
                    continue
        if cur_name is not None:
            cur_block.append(item)
    if cur_name is not None:
        jobs[cur_name] = cur_block

    parsed = {}
    for jname, block in jobs.items():
        # Find `steps:` inside this job
        steps_lines = []
        in_steps = False
        steps_indent = None
        for item in block[1:]:
            _, ln = item
            s = strip_comment(ln).rstrip()
            if not in_steps:
                if s.strip() == "steps:":
                    in_steps = True
                    steps_indent = len(s) - len(s.lstrip(" "))
                continue
            if s.strip():
                ind = len(s) - len(s.lstrip(" "))
                if ind <= steps_indent:
                    break
            steps_lines.append(item)
        parsed[jname] = {
            "lineno": block[0][0],
            "raw": "\n".join(strip_comment(r) for _, r in block),
            "steps": parse_steps_from_block(steps_lines),
        }
    return parsed

def parse_action_steps(text: str):
    lines = [(idx + 1, ln) for idx, ln in enumerate(text.splitlines())]
    steps_lines = []
    in_steps = False
    steps_indent = None
    for item in lines:
        _, ln = item
        s = strip_comment(ln).rstrip()
        if not in_steps:
            if s.strip() == "steps:":
                in_steps = True
                steps_indent = len(s) - len(s.lstrip(" "))
            continue
        if s.strip():
            ind = len(s) - len(s.lstrip(" "))
            if ind <= steps_indent:
                break
        steps_lines.append(item)
    return parse_steps_from_block(steps_lines)

GO_CACHE_PATH_RE = re.compile(
    r"(go/pkg/mod|gomodcache|gocache|go-build|golangci-lint)",
    re.IGNORECASE,
)

def is_setup_go(uses: str) -> bool:
    return uses.lower().startswith("actions/setup-go@")

def is_cache_write_action(uses: str) -> bool:
    u = uses.lower()
    return u.startswith("actions/cache@") or u.startswith("actions/cache/save@")

def is_golangci_lint(uses: str) -> bool:
    return uses.lower().startswith("golangci/golangci-lint-action@")

def is_setup_private_parsers(uses: str) -> bool:
    u = uses.strip().rstrip("/")
    return u == "./.github/actions/setup-private-parsers"

def is_explicit_false(val: str) -> bool:
    return val.strip().lower() == "false"

def is_explicit_true(val: str) -> bool:
    return val.strip().lower() == "true"

def job_touches_private_integrations(job: dict) -> bool:
    for st in job["steps"]:
        if is_setup_private_parsers(st["uses"]):
            return True
        if "INTEGRATIONS_REPO_DEPLOY_KEY_PRIVATE" in st["raw"]:
            return True
        if st["uses"].lower().startswith("actions/checkout@"):
            repo = st["with"].get("repository", "")
            if repo.strip() == "keploy/integrations":
                return True
        if "github.com/keploy/integrations" in st["run"]:
            return True
    return False

problems = []

files = subprocess.check_output(
    ["git", "ls-files", "-z", "--", ":(glob).github/**/*.yml", ":(glob).github/**/*.yaml"],
    text=False,
).split(b"\x00")
files = [f.decode("utf-8") for f in files if f]

# 1. Check .github/actions/setup-private-parsers/action.yaml
spp_path = ".github/actions/setup-private-parsers/action.yaml"
if spp_path not in files:
    problems.append(f"{spp_path}: missing composite action")
else:
    spp_text = open(spp_path, "r", encoding="utf-8").read()
    spp_steps = parse_action_steps(spp_text)
    saw_setup_go = False
    for st in spp_steps:
        if is_setup_go(st["uses"]):
            saw_setup_go = True
            cache_val = st["with"].get("cache", "")
            if not is_explicit_false(cache_val):
                problems.append(
                    f"{spp_path}:{st['lineno']}: actions/setup-go in setup-private-parsers must set `cache: false` (got {cache_val!r}); saving GOMODCACHE/GOCACHE after fetching keploy/integrations poisons public caches"
                )
        if is_cache_write_action(st["uses"]):
            problems.append(
                f"{spp_path}:{st['lineno']}: setup-private-parsers must not save caches ({st['uses']}); use read-only actions/cache/restore@v4"
            )
        if is_golangci_lint(st["uses"]):
            if not (is_explicit_true(st["with"].get("skip-cache", "")) or is_explicit_true(st["with"].get("skip-save-cache", ""))):
                problems.append(
                    f"{spp_path}:{st['lineno']}: golangci-lint-action inside setup-private-parsers must set skip-cache: true or skip-save-cache: true"
                )
    if not saw_setup_go:
        problems.append(f"{spp_path}: expected an actions/setup-go step with cache: false")

# 2. Check every workflow under .github/workflows/
for rel in sorted(files):
    if not rel.startswith(".github/workflows/"):
        continue
    text = open(rel, "r", encoding="utf-8").read()
    jobs = parse_workflow_jobs(text)
    for jname, job in jobs.items():
        if not job_touches_private_integrations(job):
            continue
        steps = job["steps"]
        # Does this job define a single-source private_parsers toggle step?
        has_pp_toggle = any(st["id"] == "private_parsers" for st in steps)
        for idx, st in enumerate(steps):
            if is_setup_go(st["uses"]):
                cache_val = st["with"].get("cache", "")
                if is_explicit_false(cache_val):
                    continue
                # Allowed ONLY when gated on the single-source private_parsers toggle
                if has_pp_toggle and cache_val.strip() == "${{ steps.private_parsers.outputs.enabled != 'true' }}":
                    continue
                problems.append(
                    f"{rel}:{st['lineno']} (job {jname}): actions/setup-go in a job that fetches keploy/integrations must set `cache: false` (or `${{{{ steps.private_parsers.outputs.enabled != 'true' }}}}` with id: private_parsers), got {cache_val!r}"
                )
            if is_golangci_lint(st["uses"]):
                skip_c = st["with"].get("skip-cache", "").strip()
                skip_s = st["with"].get("skip-save-cache", "").strip()
                ok_true = is_explicit_true(skip_c) or is_explicit_true(skip_s)
                ok_gated = has_pp_toggle and (
                    skip_c == "${{ steps.private_parsers.outputs.enabled == 'true' }}"
                    or skip_s == "${{ steps.private_parsers.outputs.enabled == 'true' }}"
                )
                if not (ok_true or ok_gated):
                    problems.append(
                        f"{rel}:{st['lineno']} (job {jname}): golangci-lint-action in a job that fetches keploy/integrations must disable cache saving on private-parser runs (skip-save-cache or skip-cache), got skip-cache={skip_c!r} skip-save-cache={skip_s!r}"
                    )
            if is_cache_write_action(st["uses"]):
                path_val = st["with"].get("path", "")
                if GO_CACHE_PATH_RE.search(path_val):
                    # Permitted ONLY if the immediately preceding step checks and purges keploy/integrations from ~/go/pkg/mod
                    prev = steps[idx - 1] if idx > 0 else None
                    prev_ok = (
                        prev is not None
                        and "keploy/integrations" in prev["run"]
                        and "rm -rf" in prev["run"]
                        and "exit 1" in prev["run"]
                    )
                    if not prev_ok:
                        problems.append(
                            f"{rel}:{st['lineno']} (job {jname}): {st['uses']} saves Go cache path {path_val!r} in a job touching keploy/integrations without an immediately preceding fail-closed purge/check step"
                        )

# 3. Check .github/workflows/golangci-lint.yml specifically (#5566 nits + single-source condition)
gl_path = ".github/workflows/golangci-lint.yml"
if gl_path in files:
    gl_text = open(gl_path, "r", encoding="utf-8").read()
    # Check on.push.branches has no `master`
    in_on = False
    in_push = False
    in_branches = False
    branches_indent = 0
    for lineno, raw in enumerate(gl_text.splitlines(), 1):
        s = strip_comment(raw).rstrip()
        if not s.strip():
            continue
        ind = len(s) - len(s.lstrip(" "))
        if ind == 0:
            in_on = s.startswith("on:")
            in_push = False
            in_branches = False
            continue
        if in_on and s.strip() == "push:":
            in_push = True
            in_branches = False
            continue
        if in_push and s.strip().startswith("branches:"):
            in_branches = True
            branches_indent = ind
            if re.search(r"\bmaster\b", s):
                problems.append(f"{gl_path}:{lineno}: on.push.branches must not list dead branch 'master'")
            continue
        if in_branches:
            if ind <= branches_indent:
                in_branches = False
                continue
            if re.match(r"^\s*-\s*['\"]?master['\"]?\s*$", s):
                problems.append(f"{gl_path}:{lineno}: on.push.branches must not list dead branch 'master'")

    gl_jobs = parse_workflow_jobs(gl_text)
    gl_job = gl_jobs.get("golangci")
    if gl_job is None:
        problems.append(f"{gl_path}: missing job 'golangci'")
    else:
        pp_steps = [st for st in gl_job["steps"] if st["id"] == "private_parsers"]
        if len(pp_steps) != 1:
            problems.append(f"{gl_path}: expected exactly one step with id: private_parsers, got {len(pp_steps)}")
        # Ensure `head.repo.fork` appears only inside the single `private_parsers` step
        fork_holders = [
            st for st in gl_job["steps"]
            if "head.repo.fork" in st["raw"] and st["id"] != "private_parsers"
        ]
        for st in fork_holders:
            problems.append(
                f"{gl_path}:{st['lineno']}: step {st['name'] or st['uses']!r} duplicates head.repo.fork instead of using steps.private_parsers.outputs.enabled"
            )
        # Ensure key steps reference steps.private_parsers.outputs.enabled
        for want_name in ("Add Private Parsers", "Configure Git to use SSH", "Check for Deprecated Dependencies"):
            found = [st for st in gl_job["steps"] if st["name"] == want_name]
            if not found:
                problems.append(f"{gl_path}: missing step {want_name!r}")
            elif found[0]["if"].strip() != "${{ steps.private_parsers.outputs.enabled == 'true' }}":
                problems.append(
                    f"{gl_path}:{found[0]['lineno']}: step {want_name!r} if: must be `${{{{ steps.private_parsers.outputs.enabled == 'true' }}}}`, got {found[0]['if']!r}"
                )
        # Ensure the check itself and its tests are wired into golangci-lint.yml
        all_runs = "\n".join(st["run"] for st in gl_job["steps"])
        for script in ("check-private-parser-caches.tests.sh", "check-private-parser-caches.sh"):
            if script not in all_runs:
                problems.append(f"{gl_path}: must invoke {script}")

if problems:
    for p in problems:
        print(f"::error::{p}", file=sys.stderr)
    print(f"private-parser cache check FAILED ({len(problems)} issue(s))", file=sys.stderr)
    sys.exit(1)

print("private-parser cache check: ok")
PY
