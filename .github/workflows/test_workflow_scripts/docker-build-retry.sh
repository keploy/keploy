# Retry wrapper for image builds that pull public base images.
#
# Sourced via:
#
#   source "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/docker-build-retry.sh"
#
# WHY THIS EXISTS
#
# Docker Hub meters anonymous pulls at 100 manifest requests per rolling
# 3600s window, keyed to the *egress IP* rather than to the machine or the
# job. Every runner behind a shared NAT therefore spends from one bucket,
# so a build can 429 because of traffic this repo never generated. When it
# happens BuildKit fails at `[internal] load metadata for <image>` and no
# image is produced, after which every later step in the script fails for a
# reason that has nothing to do with the real cause.
#
# Note this is a *mitigation, not a cure*: a retry cannot manufacture pull
# budget. It helps because the window is rolling rather than an hourly
# reset, so capacity trickles back continuously. The durable fixes are an
# authenticated pull (which moves the meter off the shared IP onto an
# account) or a pull-through registry mirror; both need credentials or
# daemon config that this script cannot provide.
#
# WHY ONLY TRANSIENT FETCHES ARE RETRIED
#
# Retrying every failure would turn a genuine 30-second compile break into
# a multi-minute one and push the compiler error far up the log. So a
# failure that is not a rate limit or a fetch that failed in transport (both
# below) aborts on the first attempt (exit 1; the ::error:: line names the
# build's own exit code).
#
# The match is on the *wording* and never on a bare "429": those three
# digits also occur in ISO-8601 timestamps and layer byte counts in this
# very output, and matching them would silently reclassify real breakage
# as a rate limit.
#
# THE MODULE PROXY IS THE OTHER TRANSIENT DEPENDENCY FETCH
#
# A build inside these images downloads Go modules, and proxy.golang.org
# fails the same way a registry does. Observed on the echo-sql lane, after
# the build had sat for two minutes:
#
#   github.com/valyala/fasttemplate@v1.2.1:
#     read "https://proxy.golang.org/@v/v1.2.1.zip":
#     stream error: stream ID 43; INTERNAL_ERROR; received from peer
#
# Only the HTTP/2 TRANSPORT wording is matched, and the reason is narrow: a
# fetch that dies in transport says so, whereas a compiler failure never does.
# Note the failure above is still emitted from a compiler line (it surfaces
# while type-checking an import 120s in), so "the compile had not started" is
# NOT the discriminator — the transport phrasing is.
#
# Two patterns were tried and removed after they collided:
#
#   unexpected eof   — cmd/compile prints "syntax error: unexpected EOF,
#                      expected }" for ANY unterminated brace, and bash prints
#                      it for an unbalanced quote in a RUN line. Matching it
#                      retried a syntax error four times and pushed the
#                      compiler line four builds up the log — exactly what the
#                      paragraph above exists to prevent.
#   proxy.golang.org — a hostname, not an error. Under the default
#                      GOPROXY=...,direct a permanent dependency error (bad
#                      checksum, unknown revision, missing module) falls through
#                      to git and never prints it, so it buys nothing; but one
#                      `go mod download -x` or an echoed ENV line would put it
#                      in the log and make that lane retry everything.
#
# Like the rate-limit handling above, this is a MITIGATION, not a cure. The cure
# is that the sample Dockerfiles run `go build` with no
# --mount=type=cache,target=/go/pkg/mod, so every lane re-fetches the whole
# module graph over the network on every build; a cache mount or vendoring in
# the samples repos would remove the exposure instead of retrying it.
#
# PIP TIMES OUT THE SAME WAY
#
# The Python lanes' images run `pip3 install -r requirements.txt`, and PyPI
# fails in transport just as the module proxy does. Observed on the macOS
# flask-mongo lane (job 119763088290), where all but the first wheel came down
# at 35-58 kB/s and pip's 15 s read timeout ran out part-way through jinja2:
#
#   pip._vendor.urllib3.exceptions.ReadTimeoutError:
#     HTTPSConnectionPool(host='files.pythonhosted.org', port=443): Read timed out.
#
# pip fetches with urllib3, which names a fetch that timed out by its exception
# class, ReadTimeoutError or ConnectTimeoutError. Only the places where pip
# prints the class for a fetch that failed for good are matched:
#   - the last line of the traceback pip dies with, ".exceptions.
#     ReadTimeoutError: HTTPSConnectionPool(...", or HTTPConnectionPool for a
#     plain-HTTP index: a download that timed out part-way, before pip 25.1
#     (the line above, from the lanes' python:3.9 image; pip 25.0.1 prints
#     the same). With the pool after it, not the class alone: a SyntaxError
#     prints the source line it failed on, and a line such as "except
#     urllib3.exceptions.ReadTimeoutError: as err:" is the developer's code,
#     not a fetch;
#   - "(Caused by ConnectTimeoutError(...))", or ReadTimeoutError, in the
#     error pip gives up a file download with, its retries spent;
#   - the Retrying line of a request's last try, "Retrying (Retry(total=0,
#     ...)) after connection broken by 'ReadTimeoutError(...)'". When that try
#     fails too on an index page, pip's own last words are "No matching
#     distribution found", the very words of a package that does not exist,
#     and this line is what tells the two apart.
# A Retrying line with tries left (total=4 down to 1) is dropped before the
# match, whatever broke the connection, a timeout or a reset: pip gets past
# most of those, and the same `pip install` may then fail for a reason of its
# own, such as a package that does not exist. Only a request that failed five
# times and then got through would still make such a failure look transient.
# pip 25.1 and later stop a download that stalls or is cut short without
# naming the class, and say so in their own code, "error: incomplete-download"
# ("This is an issue with network connectivity, not pip"), matched too (pip
# 25.1.1 says it at once, 26.0.1 after resuming five times). A plain "timed
# out" is not: it is anybody's words, a test's or a tool's.
#
# Not matched: pip 24.2 and 25.0.1 take a download cut short for a whole one
# and then report "Wheel '...' is invalid", which is also what a broken wheel
# gets; that stays a failure. Nor is a failure that only names a class, such as
# Python's "Did you mean: 'ReadTimeoutError'?" or the SyntaxError above.
#
# As for Go modules, this is a mitigation; the cure is in the samples repos.
# flask-mongo's Dockerfile runs `COPY . .` before `pip3 install -r
# requirements.txt`, and the lane rewrites files in that context before every
# build, so the install layer is never reused and every build fetches every
# wheel again. Copying requirements.txt alone and installing before the rest
# (with --mount=type=cache,target=/root/.cache/pip) would leave the shared
# Docker daemon of each Mac nothing to fetch from PyPI.
#
# docker-build-retry.tests.sh runs this helper over pip's own output for each
# of these (docker-build-retry.tests.d, which says where each log comes from).
#
# ONLY THE STEP THAT FAILED IS READ
#
# A step can meet a transient fault, get past it, and succeed: a `go mod
# download` retry loop prints its i/o timeout and goes on. If a later step then
# fails for a real reason, the whole log still holds the earlier step's words,
# and a compile break would be retried four times. So when the log is
# BuildKit's (every line of a step starts with its number, "#8 ...", and a step
# that failed says "#8 ERROR: ..."), only the failed steps' lines are matched.
# A Docker Hub rate limit is among them: BuildKit puts it on the failed step's
# own ERROR line ("#2 ERROR: ... 429 Too Many Requests"). Any other log is
# matched whole. Within the failed step only pip's recovered faults are told
# apart (above): a Go fetch fault the step got past, in a `RUN go mod download
# && go build`, still makes that step's compile break look transient.
#
# Scope caveat: the compose call sites build several services at once, and a
# failure in one cancels the others, so a service whose fetch failed in
# transport retries the build of the others too — including a sibling's
# genuine compile break, when it failed before it was cancelled.
DOCKER_BUILD_RETRY_RE="toomanyrequests|too many requests|pull rate limit|rate limit exceeded|stream error: stream id|INTERNAL_ERROR; received from peer|tls handshake timeout|i/o timeout|connection reset by peer|exceptions\\.ReadTimeoutError: HTTPS?ConnectionPool\\(|Caused by (Read|Connect)TimeoutError\\(|Retry\\(total=0, [^)]*\\)\\) after connection broken by '(Read|Connect)TimeoutError\\(|error: incomplete-download"

# _docker_build_failure_text <log>: what the transient-fault match reads in a
# failed build's log: in BuildKit's output, the lines of the steps that failed
# (#N ERROR: ...); in any other, the whole log; either without pip's Retrying
# lines that had tries left. Bytes are read as bytes and NULs dropped, so a
# stray NUL or invalid UTF-8 does not turn a step's lines into "Binary file
# matches" (nor make bash warn that it ignored a null byte). Always succeeds,
# so a caller under `set -e` reads its output.
_docker_build_failure_text() {
    local _log="$1" _ids _id
    _ids="$(LC_ALL=C sed -n 's/^#\([0-9][0-9]*\) ERROR: .*/\1/p' "$_log" | LC_ALL=C sort -u)" || true
    {
        if [ -z "$_ids" ]; then
            cat "$_log"
        else
            for _id in $_ids; do
                LC_ALL=C grep -a "^#${_id} " "$_log" || true
            done
        fi
    } | LC_ALL=C tr -d '\000' | { LC_ALL=C grep -v 'Retrying (Retry(total=[1-9]' || true; }
    return 0
}

# CONFIGURED REGISTRY MIRROR OUTAGE FALLBACK
#
# Self-hosted runners may configure a pull-through registry mirror in Docker's
# daemon config. When that mirror is unreachable, Docker Desktop's local proxy
# returns HTTP 403 ("403 connecting to <mirror>: ... dial tcp ...: host is
# down" / "connectex: ...") or times out awaiting response headers on the
# mirror URL, and BuildKit aborts at `[internal] load metadata` (or falls back
# to Docker Hub and hits 429).
#
# Because no runner address belongs in this repository, the configured mirror
# host(s) are read dynamically from `docker info`. When a failed build step
# names a configured mirror AND shows no usable answer from the registry itself
# (a proxy connect failure, transport error, TLS/x509 failure, or 5xx status —
# never a real registry client status such as 404 Not Found, 401 Unauthorized,
# or 403 Forbidden), the helper pre-pulls the Dockerfile's Docker Hub base
# images through mirror.gcr.io, tags them with their plain names, and runs the
# build once more. A wrong image name or a real build error still fails on
# attempt 1.
DOCKER_MIRROR_NO_ANSWER_RE="403 connecting to |dial tcp|connect: host is down|connect: connection refused|connect: network is unreachable|connect: no route to host|connectex:|timeout awaiting response headers|client\\.timeout|i/o timeout|context deadline exceeded|connection reset by peer|tls handshake timeout|tls: |x509: |server gave HTTP response to HTTPS client|unexpected status[^:]*: 5[0-9][0-9]|: 5[0-9][0-9] [A-Z]|no such host|unexpected eof|request canceled"
DOCKER_MIRROR_REQUEST_RE="/v2/|connecting to |failed to do request:|failed to resolve source metadata|error response from daemon|download failed after attempts=|received unexpected http status:"
# Host-less dockerd blob-phase failures in `docker pull` / `docker compose pull`
# (which run no user build steps) when a registry mirror is configured.
DOCKER_PULL_BLOB_MIRROR_RE="download failed after attempts=[0-9]+:|received unexpected http status:[[:space:]]*5[0-9][0-9]"
DOCKER_OTHER_REGISTRY_RE="registry-1\\.docker\\.io|index\\.docker\\.io|ghcr\\.io|gcr\\.io|quay\\.io"

# _docker_configured_mirrors: print configured registry mirror host[:port]
# entries reported by `docker info` (one per line, deduplicated, excluding the
# fallback mirror itself). Succeeds with empty output when none are configured.
_docker_configured_mirrors() {
    local _fallback="${DOCKER_BUILD_FALLBACK_MIRROR:-mirror.gcr.io}"
    local _raw=""
    _fallback="${_fallback#http://}"
    _fallback="${_fallback#https://}"
    _fallback="${_fallback%%/*}"

    _raw="$(docker info --format '{{range .RegistryConfig.Mirrors}}{{println .}}{{end}}' 2>/dev/null || true)"
    if [ -z "$_raw" ]; then
        _raw="$(docker info 2>/dev/null | LC_ALL=C awk '
            /^[[:space:]]*Registry Mirrors:[[:space:]]*$/ { in_m=1; next }
            in_m {
                if ($0 ~ /^[[:space:]]+https?:\/\//) {
                    sub(/^[[:space:]]+/, "")
                    sub(/[[:space:]]+$/, "")
                    print
                } else {
                    in_m=0
                }
            }
        ' || true)"
    fi
    [ -n "$_raw" ] || return 0

    printf '%s\n' "$_raw" | LC_ALL=C awk -v fb="$_fallback" '
        {
            s = $0
            gsub(/\r/, "", s)
            sub(/^[[:space:]]+/, "", s)
            sub(/[[:space:]]+$/, "", s)
            if (s == "") next
            sub(/^[Hh][Tt][Tt][Pp][Ss]?:\/\//, "", s)
            sub(/\/.*$/, "", s)
            if (s == "" || tolower(s) == tolower(fb)) next
            key = tolower(s)
            if (!seen[key]++) print s
        }
    '
    return 0
}

# _docker_failure_is_mirror_outage <failure_text>: returns 0 when any line in
# <failure_text> names a configured registry mirror host[:port] (as a bounded
# literal host token, never regex-interpreted) on a registry request line with
# a proxy-connect or transport no-answer error.
_docker_failure_is_mirror_outage() {
    local _text="$1"
    local _mirrors _m _hits _req_hits

    _mirrors="$(_docker_configured_mirrors)"
    [ -n "$_mirrors" ] || return 1

    while IFS= read -r _m; do
        [ -n "$_m" ] || continue
        _hits="$(LC_ALL=C awk -v m="$_m" '
            BEGIN { ml = tolower(m); mlen = length(ml) }
            {
                low = tolower($0)
                pos = 1
                while (1) {
                    idx = index(substr(low, pos), ml)
                    if (idx == 0) break
                    start = pos + idx - 1
                    before = (start > 1) ? substr(low, start - 1, 1) : ""
                    after = (start + mlen <= length(low)) ? substr(low, start + mlen, 1) : ""
                    ok_b = (before == "" || index(" \t/\"\047(@", before) > 0)
                    ok_a = (after == "" || index(" \t/:\"\047?,)", after) > 0)
                    if (ok_b && ok_a) {
                        print $0
                        break
                    }
                    pos = start + 1
                }
            }
        ' <<<"$_text")"
        [ -n "$_hits" ] || continue
        _req_hits="$(LC_ALL=C grep -iE "$DOCKER_MIRROR_REQUEST_RE" <<<"$_hits" || true)"
        if [ -n "$_req_hits" ] && LC_ALL=C grep -qiE "$DOCKER_MIRROR_NO_ANSWER_RE" <<<"$_req_hits"; then
            return 0
        fi
    done <<EOF
$_mirrors
EOF
    return 1
}

# _docker_pull_failure_is_mirror_outage <log_text>: pull-path outage detector
# for `docker pull` / `docker compose pull` (never `docker build`). Matches
# either a mirror-named outage line or, when a registry mirror is configured, a
# host-less dockerd blob-phase 5xx / download-failed error that does not name a
# different upstream registry.
_docker_pull_failure_is_mirror_outage() {
    local _text="$1"
    local _mirrors _blob_lines

    if _docker_failure_is_mirror_outage "$_text"; then
        return 0
    fi
    _mirrors="$(_docker_configured_mirrors)"
    [ -n "$_mirrors" ] || return 1

    _blob_lines="$(LC_ALL=C grep -iE "$DOCKER_PULL_BLOB_MIRROR_RE" <<<"$_text" || true)"
    [ -n "$_blob_lines" ] || return 1
    if LC_ALL=C grep -qiEv "$DOCKER_OTHER_REGISTRY_RE" <<<"$_blob_lines"; then
        return 0
    fi
    return 1
}

# _docker_log_green_source <label> <used_fallback> <log_file>: report which
# image source a green build or pull used, including that a fallback's local
# tag stays on the shared daemon for later jobs.
_docker_log_green_source() {
    local _label="$1"
    local _used_fallback="$2"
    local _log_file="$3"
    local _fb="${DOCKER_BUILD_FALLBACK_MIRROR:-mirror.gcr.io}"
    local _mirrors _raw_log

    if [ "$_used_fallback" -eq 1 ]; then
        echo "${_label}: succeeded using image(s) pre-pulled via ${_fb} (tagged locally on this daemon; later jobs may reuse the local tag)"
        return 0
    fi

    _mirrors="$(_docker_configured_mirrors)"
    if [ -n "$_mirrors" ]; then
        _raw_log="$(LC_ALL=C tr -d '\000' <"$_log_file")"
        if _docker_failure_is_mirror_outage "$_raw_log"; then
            echo "${_label}: succeeded after mirror warning (via BuildKit upstream fallback or local daemon cache)"
        else
            echo "${_label}: succeeded (source: configured registry mirror or local daemon cache, which may include a prior fallback's local tag)"
        fi
    else
        echo "${_label}: succeeded (source: default registry or local daemon cache)"
    fi
}

# _docker_hub_mirror_ref <plain_ref>: map a Docker Hub image reference to its
# mirror.gcr.io path; returns non-zero for images on other registries.
_docker_hub_mirror_ref() {
    local _ref="$1"
    local _fallback="${DOCKER_BUILD_FALLBACK_MIRROR:-mirror.gcr.io}"
    local _stripped _first

    _fallback="${_fallback#http://}"
    _fallback="${_fallback#https://}"
    _fallback="${_fallback%/}"

    _stripped="$_ref"
    case "$_stripped" in
        docker.io/*) _stripped="${_stripped#docker.io/}" ;;
        registry-1.docker.io/*) _stripped="${_stripped#registry-1.docker.io/}" ;;
        index.docker.io/*) _stripped="${_stripped#index.docker.io/}" ;;
    esac

    case "$_stripped" in
        */*)
            _first="${_stripped%%/*}"
            if [ "$_first" = "library" ]; then
                printf '%s/%s\n' "$_fallback" "$_stripped"
                return 0
            fi
            case "$_first" in
                *.*|*:*|localhost) return 1 ;;
            esac
            printf '%s/%s\n' "$_fallback" "$_stripped"
            return 0
            ;;
        *)
            printf '%s/library/%s\n' "$_fallback" "$_stripped"
            return 0
            ;;
    esac
}

# _docker_extract_dockerfile_images <dockerfile> [build_arg_file]
#
# Print unique base image references from FROM instructions in <dockerfile>,
# skipping `scratch`, earlier `AS <stage>` aliases, and unresolved variables.
# Global ARG defaults (before the first FROM) and CLI --build-arg overrides are
# expanded. Compatible with BSD awk (macOS) and GNU awk / mawk (Linux).
_docker_extract_dockerfile_images() {
    local _df="$1"
    local _argfile="${2:-}"
    [ -f "$_df" ] || return 0

    LC_ALL=C awk -v argfile="$_argfile" '
        function strip_quotes(v) {
            if (length(v) >= 2) {
                if ((substr(v, 1, 1) == "\"" && substr(v, length(v), 1) == "\"") ||
                    (substr(v, 1, 1) == "\047" && substr(v, length(v), 1) == "\047")) {
                    return substr(v, 2, length(v) - 2)
                }
            }
            return v
        }
        function expand_vars(s,    out, i, rest, ch, name, def, eq, k, end, body, sep) {
            out = ""
            i = 1
            while (i <= length(s)) {
                ch = substr(s, i, 1)
                if (ch != "$") {
                    out = out ch
                    i++
                    continue
                }
                rest = substr(s, i + 1)
                if (substr(rest, 1, 1) == "{") {
                    end = index(rest, "}")
                    if (end == 0) {
                        out = out "$"
                        i++
                        continue
                    }
                    body = substr(rest, 2, end - 2)
                    sep = index(body, ":-")
                    if (sep > 0) {
                        name = substr(body, 1, sep - 1)
                        def = substr(body, sep + 2)
                        if ((name in args) && args[name] != "") out = out args[name]
                        else out = out def
                    } else {
                        sep = index(body, "-")
                        if (sep > 0) {
                            name = substr(body, 1, sep - 1)
                            def = substr(body, sep + 1)
                            if (name in args) out = out args[name]
                            else out = out def
                        } else if (body in args) {
                            out = out args[body]
                        } else {
                            out = out "${" body "}"
                        }
                    }
                    i += end + 1
                    continue
                }
                name = ""
                k = 1
                while (k <= length(rest)) {
                    ch = substr(rest, k, 1)
                    if (ch ~ /[A-Za-z0-9_]/) {
                        name = name ch
                        k++
                    } else {
                        break
                    }
                }
                if (name != "" && (name in args)) {
                    out = out args[name]
                    i += length(name) + 1
                } else {
                    out = out "$"
                    i++
                }
            }
            return out
        }
        function handle_line(raw,    n, f, i, tok, img, stg, eq, k, v) {
            sub(/^[[:space:]]+/, "", raw)
            sub(/[[:space:]]+$/, "", raw)
            if (raw == "" || substr(raw, 1, 1) == "#") return
            n = split(raw, f, /[[:space:]]+/)
            if (n < 2) return
            tok = tolower(f[1])
            if (tok == "arg" && !seen_from) {
                for (i = 2; i <= n; i++) {
                    eq = index(f[i], "=")
                    if (eq > 1) {
                        k = substr(f[i], 1, eq - 1)
                        v = expand_vars(strip_quotes(substr(f[i], eq + 1)))
                        if (!(k in cli_args)) args[k] = v
                    }
                }
                return
            }
            if (tok != "from") return
            seen_from = 1
            i = 2
            while (i <= n && substr(f[i], 1, 2) == "--") i++
            if (i > n) return
            img = expand_vars(f[i])
            stg = ""
            if (i + 2 <= n && tolower(f[i + 1]) == "as") {
                stg = tolower(f[i + 2])
            }
            if (img != "" && tolower(img) != "scratch" && !(tolower(img) in stages) && index(img, "$") == 0) {
                if (!emitted[img]++) print img
            }
            if (stg != "") stages[stg] = 1
        }
        BEGIN {
            seen_from = 0
            buf = ""
            if (argfile != "") {
                while ((getline line < argfile) > 0) {
                    gsub(/\r/, "", line)
                    eq = index(line, "=")
                    if (eq > 1) {
                        k = substr(line, 1, eq - 1)
                        v = substr(line, eq + 1)
                        cli_args[k] = 1
                        args[k] = v
                    }
                }
                close(argfile)
            }
        }
        {
            gsub(/\r/, "")
            if (buf == "" && $0 ~ /^[[:space:]]*#/) next
            if ($0 ~ /\\[[:space:]]*$/) {
                sub(/\\[[:space:]]*$/, "")
                buf = buf $0 " "
                next
            }
            buf = buf $0
            handle_line(buf)
            buf = ""
        }
        END {
            if (buf != "") handle_line(buf)
        }
    ' "$_df"
}

# _docker_compose_extract_builds <compose_file> [service_filter_space_sep]
#
# Emit one Dockerfile path per line for services with a `build:` section
# (supporting scalar `build: ./dir`, block mapping `build:\n  context: ...`,
# and inline flow mapping `build: { context: ..., dockerfile: ... }`).
_docker_compose_extract_builds() {
    local _cf="$1"
    local _filter="${2:-}"
    local _cdir
    [ -f "$_cf" ] || return 0
    _cdir="$(dirname "$_cf")"

    LC_ALL=C awk -v cdir="$_cdir" -v filter="$_filter" '
        function trim(s) {
            sub(/^[[:space:]]+/, "", s)
            sub(/[[:space:]]+$/, "", s)
            return s
        }
        function strip_comment(s,    in_s, in_d, i, ch, prev) {
            in_s = 0; in_d = 0
            for (i = 1; i <= length(s); i++) {
                ch = substr(s, i, 1)
                if (ch == "\047" && !in_d) in_s = !in_s
                else if (ch == "\"" && !in_s) in_d = !in_d
                else if (ch == "#" && !in_s && !in_d) {
                    prev = (i > 1) ? substr(s, i - 1, 1) : ""
                    if (prev == "" || prev == " " || prev == "\t") return substr(s, 1, i - 1)
                }
            }
            return s
        }
        function unquote(s) {
            s = trim(s)
            if (length(s) >= 2) {
                if ((substr(s, 1, 1) == "\"" && substr(s, length(s), 1) == "\"") ||
                    (substr(s, 1, 1) == "\047" && substr(s, length(s), 1) == "\047")) {
                    return substr(s, 2, length(s) - 2)
                }
            }
            return s
        }
        function parse_flow_build(body,    in_s, in_d, depth, i, ch, start, part, colon, k, v) {
            # body is the text inside `{ ... }` of an inline YAML flow mapping.
            in_s = 0; in_d = 0; depth = 0; start = 1
            body = body ","
            for (i = 1; i <= length(body); i++) {
                ch = substr(body, i, 1)
                if (ch == "\047" && !in_d) in_s = !in_s
                else if (ch == "\"" && !in_s) in_d = !in_d
                else if (!in_s && !in_d) {
                    if (ch == "{" || ch == "[") depth++
                    else if ((ch == "}" || ch == "]") && depth > 0) depth--
                    else if (ch == "," && depth == 0) {
                        part = trim(substr(body, start, i - start))
                        start = i + 1
                        colon = index(part, ":")
                        if (colon > 1) {
                            k = unquote(substr(part, 1, colon - 1))
                            v = unquote(substr(part, colon + 1))
                            if (k == "context") build_ctx = v
                            else if (k == "dockerfile") build_df = v
                        }
                    }
                }
            }
        }
        function join_path(base, p) {
            if (p == "" || p == ".") return base
            if (substr(p, 1, 1) == "/") return p
            if (base == "." || base == "") return p
            return base "/" p
        }
        function emit_svc(    ctx, df) {
            if (!has_build) return
            if (want_count > 0 && !(cur_svc in want)) return
            ctx = join_path(cdir, (build_ctx != "" ? build_ctx : "."))
            if (build_df != "") {
                df = join_path(ctx, build_df)
            } else {
                df = join_path(ctx, "Dockerfile")
            }
            if (!seen_df[df]++) print df
        }
        function indent_of(s,    n) {
            n = 0
            while (n < length(s) && substr(s, n + 1, 1) == " ") n++
            return n
        }
        BEGIN {
            in_services = 0; svc_indent = -1; svc_prop_indent = -1; cur_svc = ""
            in_build = 0; build_indent = -1; build_prop_indent = -1
            has_build = 0; build_ctx = ""; build_df = ""
            want_count = split(filter, wf, /[[:space:]]+/)
            if (filter == "") want_count = 0
            for (i = 1; i <= want_count; i++) if (wf[i] != "") want[wf[i]] = 1
        }
        {
            gsub(/\r/, "")
            line = strip_comment($0)
            t = trim(line)
            if (t == "") next
            ind = indent_of(line)

            if (ind == 0) {
                if (in_services) emit_svc()
                has_build = 0; in_build = 0; cur_svc = ""
                svc_indent = -1; svc_prop_indent = -1
                build_indent = -1; build_prop_indent = -1
                in_services = (t ~ /^services:[[:space:]]*$/)
                next
            }
            if (!in_services) next

            if (svc_indent < 0 || ind == svc_indent) {
                if (t ~ /^[A-Za-z0-9_.-]+:[[:space:]]*$/) {
                    emit_svc()
                    svc_indent = ind
                    svc_prop_indent = -1
                    cur_svc = substr(t, 1, index(t, ":") - 1)
                    has_build = 0; in_build = 0; build_indent = -1; build_prop_indent = -1
                    build_ctx = ""; build_df = ""
                    next
                }
            }
            if (cur_svc == "" || ind <= svc_indent) next

            if (svc_prop_indent < 0) svc_prop_indent = ind

            if (in_build && ind <= build_indent) {
                in_build = 0
                build_prop_indent = -1
            }
            if (ind == svc_prop_indent && t ~ /^build:/) {
                has_build = 1
                raw_val = trim(substr(t, 7))
                if (raw_val == "") {
                    in_build = 1
                    build_indent = ind
                    build_prop_indent = -1
                } else if (substr(raw_val, 1, 1) == "{" && substr(raw_val, length(raw_val), 1) == "}") {
                    parse_flow_build(substr(raw_val, 2, length(raw_val) - 2))
                } else {
                    build_ctx = unquote(raw_val)
                }
                next
            }
            if (in_build && ind > build_indent) {
                if (build_prop_indent < 0) build_prop_indent = ind
                if (ind == build_prop_indent) {
                    if (t ~ /^context:/) {
                        build_ctx = unquote(substr(t, 9))
                    } else if (t ~ /^dockerfile:/) {
                        build_df = unquote(substr(t, 12))
                    }
                }
            }
        }
        END {
            if (in_services) emit_svc()
        }
    ' "$_cf"
}

# _docker_compose_extract_images <compose_file> [service_filter_space_sep]
#
# Emit one `image:` reference per line for pull-only services in <compose_file>
# (skipping services that define `build:`, whose `image:` tags the local build,
# and matching `image:` / `build:` only at direct service-property indentation).
_docker_compose_extract_images() {
    local _cf="$1"
    local _filter="${2:-}"
    [ -f "$_cf" ] || return 0

    LC_ALL=C awk -v filter="$_filter" '
        function trim(s) {
            sub(/^[[:space:]]+/, "", s)
            sub(/[[:space:]]+$/, "", s)
            return s
        }
        function strip_comment(s,    in_s, in_d, i, ch, prev) {
            in_s = 0; in_d = 0
            for (i = 1; i <= length(s); i++) {
                ch = substr(s, i, 1)
                if (ch == "\047" && !in_d) in_s = !in_s
                else if (ch == "\"" && !in_s) in_d = !in_d
                else if (ch == "#" && !in_s && !in_d) {
                    prev = (i > 1) ? substr(s, i - 1, 1) : ""
                    if (prev == "" || prev == " " || prev == "\t") return substr(s, 1, i - 1)
                }
            }
            return s
        }
        function unquote(s) {
            s = trim(s)
            if (length(s) >= 2) {
                if ((substr(s, 1, 1) == "\"" && substr(s, length(s), 1) == "\"") ||
                    (substr(s, 1, 1) == "\047" && substr(s, length(s), 1) == "\047")) {
                    return substr(s, 2, length(s) - 2)
                }
            }
            return s
        }
        function indent_of(s,    n) {
            n = 0
            while (n < length(s) && substr(s, n + 1, 1) == " ") n++
            return n
        }
        function emit_svc() {
            if (cur_svc == "" || svc_has_build || svc_img == "") return
            if (want_count > 0 && !(cur_svc in want)) return
            if (index(svc_img, "$") == 0 && !seen[svc_img]++) print svc_img
        }
        BEGIN {
            in_services = 0; svc_indent = -1; svc_prop_indent = -1
            cur_svc = ""; svc_has_build = 0; svc_img = ""
            want_count = split(filter, wf, /[[:space:]]+/)
            if (filter == "") want_count = 0
            for (i = 1; i <= want_count; i++) if (wf[i] != "") want[wf[i]] = 1
        }
        {
            gsub(/\r/, "")
            line = strip_comment($0)
            t = trim(line)
            if (t == "") next
            ind = indent_of(line)
            if (ind == 0) {
                if (in_services) emit_svc()
                in_services = (t ~ /^services:[[:space:]]*$/)
                svc_indent = -1; svc_prop_indent = -1
                cur_svc = ""; svc_has_build = 0; svc_img = ""
                next
            }
            if (!in_services) next
            if (svc_indent < 0 || ind == svc_indent) {
                if (t ~ /^[A-Za-z0-9_.-]+:[[:space:]]*$/) {
                    emit_svc()
                    svc_indent = ind
                    svc_prop_indent = -1
                    cur_svc = substr(t, 1, index(t, ":") - 1)
                    svc_has_build = 0; svc_img = ""
                    next
                }
            }
            if (cur_svc == "" || ind <= svc_indent) next
            if (svc_prop_indent < 0) svc_prop_indent = ind
            if (ind == svc_prop_indent) {
                if (t ~ /^build:/) {
                    svc_has_build = 1
                } else if (t ~ /^image:/) {
                    svc_img = unquote(substr(t, 7))
                }
            }
        }
        END {
            if (in_services) emit_svc()
        }
    ' "$_cf"
}

# _docker_default_compose_file: print the first default compose file in $PWD.
_docker_default_compose_file() {
    local _cand
    for _cand in compose.yaml compose.yml docker-compose.yml docker-compose.yaml; do
        if [ -f "$_cand" ]; then
            printf '%s\n' "$_cand"
            return 0
        fi
    done
    return 1
}

# _docker_prepull_image_via_fallback <plain_ref>: pull a single Docker Hub
# image through mirror.gcr.io (retrying once on a transient network error) and
# tag it with its plain name. Returns 0 when pulled and tagged, 2 when the
# image is not on Docker Hub (skipped), or 1 on pull/tag failure.
_docker_prepull_image_via_fallback() {
    local _plain="$1"
    local _mirror_ref _tag_target _pull_log _pull_rc _pull_attempt _pull_backoff _pull_text _restore_e=0

    _mirror_ref="$(_docker_hub_mirror_ref "$_plain")" || return 2
    case "$_plain" in
        *@*)
            _tag_target="${_plain%%@*}"
            case "$_tag_target" in
                *:*) ;;
                *)
                    # Digest-only refs without a tag cannot be re-tagged to their
                    # plain Docker Hub name via `docker tag`, so skip rather than
                    # claiming the plain name is locally resident.
                    return 2
                    ;;
            esac
            ;;
        *)
            _tag_target="$_plain"
            ;;
    esac
    case "$-" in *e*) _restore_e=1 ;; esac
    _pull_backoff="${DOCKER_PULL_RETRY_BACKOFF:-${DOCKER_BUILD_RETRY_BACKOFF:-5}}"
    _pull_log="$(mktemp "${TMPDIR:-/tmp}/docker-fallback-pull.XXXXXX")"
    _pull_attempt=1
    while : ; do
        echo "Registry mirror unreachable; pulling ${_plain} via ${_mirror_ref}"
        set +e
        docker pull "$_mirror_ref" 2>&1 | tee "$_pull_log"
        _pull_rc=${PIPESTATUS[0]}
        if [ "$_restore_e" -eq 1 ]; then set -e; fi
        if [ "$_pull_rc" -eq 0 ]; then
            break
        fi
        _pull_text="$(LC_ALL=C tr -d '\000' <"$_pull_log")"
        if [ "$_pull_attempt" -lt 2 ] && LC_ALL=C grep -qiE "$DOCKER_PULL_RETRY_RE" <<<"$_pull_text"; then
            echo "Transient failure pulling ${_mirror_ref} (exit ${_pull_rc}); retrying fallback pull once in ${_pull_backoff}s..."
            if [ "$_pull_backoff" -gt 0 ]; then
                sleep "$_pull_backoff"
            fi
            _pull_attempt=$((_pull_attempt + 1))
            continue
        fi
        echo "Fallback pull of ${_mirror_ref} for ${_plain} failed (exit ${_pull_rc})." >&2
        rm -f "$_pull_log"
        return 1
    done
    rm -f "$_pull_log"
    if ! docker tag "$_mirror_ref" "$_tag_target"; then
        echo "Failed to tag ${_mirror_ref} as ${_tag_target}." >&2
        return 1
    fi
    return 0
}

# _docker_fallback_prepull_for_build <cmd...>: inspect the build command to
# locate its Dockerfile(s), extract their Docker Hub base images, pull each
# through mirror.gcr.io, and tag it with its plain name. Returns 0 iff at least
# one base image was pulled and tagged cleanly.
_docker_fallback_prepull_for_build() {
    local _argfile _mode="" _df="" _ctx="" _cfiles="" _svcs=""
    local _files="" _images="" _img _pulled=0 _rc=0 _f _cand

    _argfile="$(mktemp "${TMPDIR:-/tmp}/docker-build-args.XXXXXX")"

    # Identify `docker build`, `docker buildx build`, or `docker compose build`.
    if [ "${1:-}" = "docker-compose" ]; then
        _mode="compose"
        shift
    elif [ "${1:-}" = "docker" ]; then
        shift
        if [ "${1:-}" = "compose" ]; then
            _mode="compose"
            shift
        elif [ "${1:-}" = "buildx" ] && [ "${2:-}" = "build" ]; then
            _mode="build"
            shift 2
        elif [ "${1:-}" = "build" ]; then
            _mode="build"
            shift
        fi
    fi

    if [ "$_mode" = "build" ]; then
        while [ "$#" -gt 0 ]; do
            case "$1" in
                -f|--file)
                    if [ "$#" -ge 2 ]; then _df="$2"; shift 2; else shift; fi
                    ;;
                --file=*)
                    _df="${1#--file=}"; shift
                    ;;
                --build-arg)
                    if [ "$#" -ge 2 ]; then printf '%s\n' "$2" >>"$_argfile"; shift 2; else shift; fi
                    ;;
                --build-arg=*)
                    printf '%s\n' "${1#--build-arg=}" >>"$_argfile"; shift
                    ;;
                -t|--tag|--target|--platform|--network|--progress|--output|-o|--cache-from|--cache-to|--label|--secret|--ssh|--shm-size|--add-host|--ulimit|--memory|-m|--cpu-shares|-c|--cpus|--cpuset-cpus|--cpuset-mems|--iidfile|--metadata-file|--builder|--provenance|--sbom|--attest)
                    if [ "$#" -ge 2 ]; then shift 2; else shift; fi
                    ;;
                --)
                    shift
                    if [ "$#" -ge 1 ]; then _ctx="$1"; fi
                    break
                    ;;
                -*)
                    shift
                    ;;
                *)
                    _ctx="$1"
                    shift
                    ;;
            esac
        done
        if [ -n "$_df" ]; then
            _files="$_df"
        else
            _ctx="${_ctx:-.}"
            _files="${_ctx%/}/Dockerfile"
        fi
    elif [ "$_mode" = "compose" ]; then
        local _in_build=0
        while [ "$#" -gt 0 ]; do
            if [ "$_in_build" -eq 0 ]; then
                case "$1" in
                    build)
                        _in_build=1; shift
                        ;;
                    -f|--file)
                        if [ "$#" -ge 2 ]; then
                            _cfiles="${_cfiles:+${_cfiles}
}$2"
                            shift 2
                        else
                            shift
                        fi
                        ;;
                    --file=*)
                        _cfiles="${_cfiles:+${_cfiles}
}${1#--file=}"; shift
                        ;;
                    -p|--project-name|--project-directory|--env-file|--profile|--ansi|--progress)
                        if [ "$#" -ge 2 ]; then shift 2; else shift; fi
                        ;;
                    *)
                        shift
                        ;;
                esac
            else
                case "$1" in
                    --build-arg)
                        if [ "$#" -ge 2 ]; then printf '%s\n' "$2" >>"$_argfile"; shift 2; else shift; fi
                        ;;
                    --build-arg=*)
                        printf '%s\n' "${1#--build-arg=}" >>"$_argfile"; shift
                        ;;
                    --memory|-m|--ssh|--builder)
                        if [ "$#" -ge 2 ]; then shift 2; else shift; fi
                        ;;
                    -*)
                        shift
                        ;;
                    *)
                        _svcs="${_svcs:+${_svcs} }$1"
                        shift
                        ;;
                esac
            fi
        done
        if [ -z "$_cfiles" ]; then
            _cand="$(_docker_default_compose_file || true)"
            [ -n "$_cand" ] && _cfiles="$_cand"
        fi
        while IFS= read -r _f; do
            [ -n "$_f" ] || continue
            _cand="$(_docker_compose_extract_builds "$_f" "$_svcs")"
            [ -n "$_cand" ] && _files="${_files:+${_files}
}${_cand}"
        done <<EOF
$_cfiles
EOF
    elif [ -f "./Dockerfile" ]; then
        _files="./Dockerfile"
    fi

    while IFS= read -r _f; do
        [ -n "$_f" ] || continue
        [ -f "$_f" ] || continue
        _cand="$(_docker_extract_dockerfile_images "$_f" "$_argfile")"
        [ -n "$_cand" ] && _images="${_images:+${_images}
}${_cand}"
    done <<EOF
$_files
EOF
    rm -f "$_argfile"

    if [ -z "$_images" ]; then
        return 1
    fi

    _images="$(printf '%s\n' "$_images" | LC_ALL=C awk '!seen[$0]++')"
    while IFS= read -r _img; do
        [ -n "$_img" ] || continue
        _rc=0
        _docker_prepull_image_via_fallback "$_img" || _rc=$?
        if [ "$_rc" -eq 0 ]; then
            _pulled=$((_pulled + 1))
        elif [ "$_rc" -eq 1 ]; then
            return 1
        fi
    done <<EOF
$_images
EOF
    [ "$_pulled" -gt 0 ]
}

# docker_build_retry <command> [args...]
#
# Runs the build, echoing its output, and retries with exponential backoff
# only while the failed step looks transient — a Docker Hub rate limit, or a
# module, registry or PyPI fetch that failed in transport rather than in the
# compiler. When a configured registry mirror is unreachable (no answer from
# the registry itself), pre-pulls the Dockerfile's Docker Hub base images
# through mirror.gcr.io, tags them with their plain names, and builds once more.
docker_build_retry() {
    local _max="${DOCKER_BUILD_RETRY_ATTEMPTS:-4}"
    local _backoff="${DOCKER_BUILD_RETRY_BACKOFF:-15}"
    local _attempt=1
    local _rc=0
    local _log
    local _failure
    local _restore_errexit=0
    local _mirror_fallback_done=0
    local _used_mirror_fallback=0

    # Several callers run under `set -e`; some do not. Suspend it around the
    # build so a failure lands in $_rc for inspection instead of killing the
    # shell, then put the caller's setting back exactly as it was.
    case "$-" in *e*) _restore_errexit=1 ;; esac

    # Explicit template: BSD mktemp on the macOS runners has no default one.
    _log="$(mktemp "${TMPDIR:-/tmp}/docker-build-retry.XXXXXX")"

    while : ; do
        echo "docker_build_retry: $* (attempt ${_attempt}/${_max})"

        set +e
        "$@" 2>&1 | tee "$_log"
        _rc=${PIPESTATUS[0]}
        if [ "$_restore_errexit" -eq 1 ]; then set -e; fi

        if [ "$_rc" -eq 0 ]; then
            _docker_log_green_source "docker_build_retry" "$_used_mirror_fallback" "$_log"
            rm -f "$_log"
            return 0
        fi

        # Read into a variable first, so the match does not depend on how
        # the text's writers end: `grep -q` on a pipe quits at its first
        # match, and the callers run under pipefail. Matched as bytes, as
        # it was read: in a UTF-8 locale an invalid byte inside a line can
        # keep that line from matching.
        _failure="$(_docker_build_failure_text "$_log")"

        if [ "$_mirror_fallback_done" -eq 0 ] && _docker_failure_is_mirror_outage "$_failure"; then
            _mirror_fallback_done=1
            set +e
            _docker_fallback_prepull_for_build "$@"
            local _fb_rc=$?
            if [ "$_restore_errexit" -eq 1 ]; then set -e; fi
            if [ "$_fb_rc" -eq 0 ]; then
                _used_mirror_fallback=1
                echo "Base image(s) pre-pulled via ${DOCKER_BUILD_FALLBACK_MIRROR:-mirror.gcr.io} and tagged locally on this daemon; rebuilding once more..."
                _attempt=$((_attempt + 1))
                if [ "$_attempt" -gt "$_max" ]; then
                    _max="$_attempt"
                fi
                continue
            fi
            echo "::warning::Configured registry mirror is unreachable and fallback pre-pull via ${DOCKER_BUILD_FALLBACK_MIRROR:-mirror.gcr.io} failed; falling through to standard retry handling."
        fi

        if ! LC_ALL=C grep -qiE "$DOCKER_BUILD_RETRY_RE" <<<"$_failure"; then
            echo "::error::'$*' failed with exit code ${_rc}. The failure above is not a transient fetch (rate limit or transport), so retrying would only bury it. Not retrying."
            rm -f "$_log"
            exit 1
        fi

        if [ "$_attempt" -ge "$_max" ]; then
            echo "::error::'$*' failed after ${_max} attempts: the last failure is above. A fetch that never clears is usually an egress-IP rate limit or an upstream outage rather than a defect in this change — but read the message rather than assuming."
            rm -f "$_log"
            exit 1
        fi

        echo "Transient fetch failure (exit ${_rc}); retrying in ${_backoff}s…"
        sleep "$_backoff"
        _attempt=$((_attempt + 1))
        _backoff=$((_backoff * 2))
    done
}

# WHAT ELSE IS WORTH RETRYING WHEN FETCHING AN IMAGE
#
# A build fails at "load metadata" when Docker Hub meters it. Fetching an
# image fails the same way, but also on plain network faults that say nothing
# about the image — the daemon could not reach the registry at all:
#
#   docker: Error response from daemon: Get "https://registry-1.docker.io/v2/":
#     net/http: request canceled while waiting for connection
#     (Client.Timeout exceeded while awaiting headers)
#
# That is what this covers. Via `docker run` it surfaces as exit 125 — the
# daemon refusing to create the container — so the lane goes red having
# executed no test and asserted nothing.
#
# The same "only retry what is transient" rule applies, and matters more here
# because the permanent failures are ordinary mistakes: an unknown manifest
# (bad tag), denied access (private image), or no matching platform (an arm64
# runner, an amd64-only image). Retrying those wastes minutes and then blames
# a network fault that never happened, sending the next reader after the wrong
# cause. They abort on the first attempt, showing docker's own message.
DOCKER_PULL_RETRY_RE="${DOCKER_BUILD_RETRY_RE}|client\.timeout|context deadline exceeded|connection refused|temporary failure|no such host|unexpected eof|request canceled"

# _docker_fallback_prepull_for_compose <compose_pull_args...>: extract `image:`
# references for compose services and pre-pull Docker Hub images via
# mirror.gcr.io. Returns 0 iff at least one image was pulled and tagged cleanly.
_docker_fallback_prepull_for_compose() {
    local _cfiles="" _svcs="" _f _cand _images="" _img _pulled=0 _rc=0
    while [ "$#" -gt 0 ]; do
        case "$1" in
            -f|--file)
                if [ "$#" -ge 2 ]; then
                    _cfiles="${_cfiles:+${_cfiles}
}$2"
                    shift 2
                else
                    shift
                fi
                ;;
            --file=*)
                _cfiles="${_cfiles:+${_cfiles}
}${1#--file=}"; shift
                ;;
            --policy|--policy=*|-q|--quiet|--ignore-pull-failures|--include-deps|--ignore-buildable)
                if [ "$1" = "--policy" ] && [ "$#" -ge 2 ]; then shift 2; else shift; fi
                ;;
            -*)
                shift
                ;;
            *)
                _svcs="${_svcs:+${_svcs} }$1"
                shift
                ;;
        esac
    done
    if [ -z "$_cfiles" ]; then
        _cand="$(_docker_default_compose_file || true)"
        [ -n "$_cand" ] && _cfiles="$_cand"
    fi
    while IFS= read -r _f; do
        [ -n "$_f" ] || continue
        _cand="$(_docker_compose_extract_images "$_f" "$_svcs")"
        [ -n "$_cand" ] && _images="${_images:+${_images}
}${_cand}"
    done <<EOF
$_cfiles
EOF
    [ -n "$_images" ] || return 1
    _images="$(printf '%s\n' "$_images" | LC_ALL=C awk '!seen[$0]++')"
    while IFS= read -r _img; do
        [ -n "$_img" ] || continue
        _rc=0
        _docker_prepull_image_via_fallback "$_img" || _rc=$?
        if [ "$_rc" -eq 0 ]; then
            _pulled=$((_pulled + 1))
        elif [ "$_rc" -eq 1 ]; then
            return 1
        fi
    done <<EOF
$_images
EOF
    [ "$_pulled" -gt 0 ]
}

# _docker_fetch_retry <what> <command> [args...]
#
# Shared body of docker_pull_retry / docker_compose_pull_retry: run the fetch,
# retry only while the failure looks transient, abort otherwise. <what> names
# the target in the messages.
_docker_fetch_retry() {
    local _what="$1"; shift
    local _max="${DOCKER_PULL_RETRY_ATTEMPTS:-4}"
    local _backoff="${DOCKER_PULL_RETRY_BACKOFF:-5}"
    local _attempt=1
    local _rc=0
    local _log
    local _log_text
    local _restore_errexit=0
    local _mirror_fallback_done=0
    local _used_mirror_fallback=0

    case "$-" in *e*) _restore_errexit=1 ;; esac
    _log="$(mktemp "${TMPDIR:-/tmp}/docker-pull-retry.XXXXXX")"

    while : ; do
        echo "fetching ${_what}: $* (attempt ${_attempt}/${_max})"

        set +e
        "$@" 2>&1 | tee "$_log"
        _rc=${PIPESTATUS[0]}
        if [ "$_restore_errexit" -eq 1 ]; then set -e; fi

        if [ "$_rc" -eq 0 ]; then
            _docker_log_green_source "fetching ${_what}" "$_used_mirror_fallback" "$_log"
            rm -f "$_log"
            return 0
        fi

        _log_text="$(LC_ALL=C tr -d '\000' <"$_log")"
        if [ "$_mirror_fallback_done" -eq 0 ] && _docker_pull_failure_is_mirror_outage "$_log_text"; then
            _mirror_fallback_done=1
            if [ "${1:-}" = "docker" ] && [ "${2:-}" = "pull" ] && [ -n "${3:-}" ]; then
                set +e
                _docker_prepull_image_via_fallback "$3"
                local _fb_rc=$?
                if [ "$_restore_errexit" -eq 1 ]; then set -e; fi
                if [ "$_fb_rc" -eq 0 ]; then
                    _docker_log_green_source "fetching ${_what}" 1 "$_log"
                    rm -f "$_log"
                    return 0
                fi
                if [ "$_fb_rc" -eq 1 ]; then
                    echo "::warning::Configured registry mirror is unreachable and fallback pull via ${DOCKER_BUILD_FALLBACK_MIRROR:-mirror.gcr.io} failed; falling through to standard retry handling."
                fi
            elif [ "${1:-}" = "docker" ] && [ "${2:-}" = "compose" ] && [ "${3:-}" = "pull" ]; then
                set +e
                shift 3
                _docker_fallback_prepull_for_compose ${1+"$@"}
                local _fb_rc=$?
                set -- docker compose pull ${1+"$@"}
                if [ "$_restore_errexit" -eq 1 ]; then set -e; fi
                if [ "$_fb_rc" -eq 0 ]; then
                    _used_mirror_fallback=1
                    echo "Compose image(s) pre-pulled via ${DOCKER_BUILD_FALLBACK_MIRROR:-mirror.gcr.io} and tagged locally on this daemon; verifying once more..."
                    _attempt=$((_attempt + 1))
                    if [ "$_attempt" -gt "$_max" ]; then
                        _max="$_attempt"
                    fi
                    continue
                fi
                echo "::warning::Configured registry mirror is unreachable and fallback compose pull via ${DOCKER_BUILD_FALLBACK_MIRROR:-mirror.gcr.io} failed; falling through to standard retry handling."
            fi
        fi

        if ! LC_ALL=C grep -qiE "$DOCKER_PULL_RETRY_RE" <<<"$_log_text"; then
            echo "::error::fetching ${_what} failed with exit code ${_rc} for a reason retrying will not clear. Docker's own message is above and carries the diagnosis. If it points at the daemon rather than the image, check 'docker info' and free disk on the runner."
            rm -f "$_log"
            exit 1
        fi

        if [ "$_attempt" -ge "$_max" ]; then
            echo "::error::fetching ${_what} did not succeed in ${_max} attempts; the last failure is above. The lane never ran its test."
            rm -f "$_log"
            exit 1
        fi

        echo "Transient registry failure fetching ${_what} (exit ${_rc}); retrying in ${_backoff}s…"
        sleep "$_backoff"
        _attempt=$((_attempt + 1))
        _backoff=$((_backoff * 2))
    done
}

# docker_pull_retry <image>
#
# Fetch an image before the `docker run` that would otherwise pull it
# implicitly.
#
# This does NOT retry a test. It runs before the application starts and
# short-circuits the moment the image is local, so once it returns the lane
# executes exactly once and any later failure stands on its own.
docker_pull_retry() {
    local _image="${1:-}"

    if [ -z "$_image" ]; then
        echo "::error::docker_pull_retry: called with no image"
        exit 1
    fi

    # Already resident from an earlier step or a warm runner cache. Returning
    # here also spends no manifest request, which is the budget the rate limit
    # above meters.
    if docker image inspect "$_image" >/dev/null 2>&1; then
        echo "fetching ${_image}: already present in local daemon cache (no registry request; may include a prior fallback's local tag)"
        return 0
    fi

    _docker_fetch_retry "$_image" docker pull "$_image"
}

# docker_compose_pull_retry [compose args...]
#
# The compose equivalent: `docker compose up -d` pulls implicitly too, so a
# compose-started dependency is exposed to exactly the same registry failure
# as a `docker run` one. Pull first so the failure is attributed and retried.
# Unlike the single-image form this cannot short-circuit on one `docker image
# inspect`, so it defers to compose's own per-service resident check via
# --policy missing (see below).
docker_compose_pull_retry() {
    # --policy missing matters: `docker compose pull` defaults to "always" and
    # re-contacts the registry even when every image is already local, so an
    # unconditional pull SPENDS the same metered budget the rate-limit handling
    # above exists to protect. `docker compose up` itself defaults to "missing",
    # so without this flag guarding a lane would cost it more requests than
    # leaving it unguarded. Needs compose >= v2.22.
    _docker_fetch_retry "the compose services" docker compose pull --policy missing ${1+"$@"}
}
