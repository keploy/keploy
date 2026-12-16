#!/bin/bash

source ./../../.github/workflows/test_workflow_scripts/test-iid.sh
source "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/docker-build-retry.sh"
# test_run_count, and keploy_exited: names a keploy command that exited non-zero.
source "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/keploy-exit-helpers.sh"

# Build Docker Image and pre-pull compose dependency images with retry.
docker_build_retry docker compose build
docker_compose_pull_retry

# Remove any preexisting keploy tests and mocks.
sudo rm -rf keploy/

# Update the global noise to ts in the config file.
config_file="./keploy.yml"
# Keploy's config now carries only the settings that DIFFER from its
# defaults, so patching a default value out of the generated file with
# `sed` silently patched nothing: the noise rule vanished and every
# replay diffed on the fields it was meant to mask. Write what this
# test needs instead of editing what the generator happened to print.
cat > "$config_file" <<'KEPLOY_CFG'
test:
    globalNoise:
        global: {"body": {"ts":[]}}
KEPLOY_CFG

container_kill() {
    REC_PID="$(pgrep -n -f "$(basename "${RECORD_BIN:-keploy}") record" || true)"
    echo "$REC_PID Keploy PID"
    echo "Killing keploy"
    sudo kill -INT "$REC_PID" 2>/dev/null || true
}

send_request(){
    sleep 10
    app_started=false
    while [ "$app_started" = false ]; do
        if curl -X GET http://localhost:8082/health; then
            app_started=true
        fi
        sleep 3
    done
    echo "App started"
    # Make curl calls to record the test cases and mocks.
    curl --request POST \
      --url http://localhost:8082/url \
      --header 'content-type: application/json' \
      --data '{
      "url": "https://google.com"
    }'

    curl --request POST \
      --url http://localhost:8082/url \
      --header 'content-type: application/json' \
      --data '{
      "url": "https://facebook.com"
    }'

    curl -X GET http://localhost:8082/health

    # Wait for 5 seconds for keploy to record the test cases and mocks.
    sleep 5
    container_kill
    wait
}

do_record_iteration() {
    local i="$1"
    local extra_flags="${2:-}"
    local label="${extra_flags:+_json}"
    local log="echoApp${label}.txt"
    local container_name="echoApp"
    send_request &
    # The record's own exit, not tee's: the step sets no pipefail, so the
    # pipeline's status is tee's, and a record that exited non-zero went on
    # to the next iteration. Without pipefail the && takes it from
    # PIPESTATUS; with pipefail the pipeline's status is the record's and
    # the || takes it, so neither shell ends the step at this line.
    local rc
    # shellcheck disable=SC2086
    $RECORD_BIN record $extra_flags -c "docker compose up" --container-name "$container_name" --generateGithubActions=false |& tee "$log" && rc=${PIPESTATUS[0]} || rc=$?
    # The record ends at send_request's SIGINT: logged here, after that stop.
    echo "keploy record (iteration ${i}${label:+, json}) exited ${rc}"

    if grep "WARNING: DATA RACE" "$log"; then
        echo "Race condition detected in recording, stopping pipeline..."
        cat "$log"
        exit 1
    fi
    if grep "ERROR" "$log"; then
        echo "Error found in pipeline..."
        cat "$log"
        cat "docker-compose-tmp.yaml"
        exit 1
    fi
    # The agent says one of these when it was handed no control-plane token:
    # an agent from a release before agents refused to start without one
    # ("running WITHOUT authentication", the cross-version cells' released
    # binary) then served /agent/pcap/keylog, /agent/stop and
    # /agent/storemocks to anything that could reach the port, and the run
    # still passed; one from then on refuses to start ("no control-plane
    # token").
    #
    # keploy probes for this itself at the readiness gate and logs an ERROR,
    # which the check above already catches. This is the second line of
    # defence, on the handoff most likely to break: keploy rewrites this
    # compose file heavily, and losing the agent service's KEPLOY_AGENT_TOKEN
    # environment entry in one of those rewrites — or compose not being given
    # the value to fill it from — is exactly the silent regression this guards.
    if grep -qE "running WITHOUT authentication|no control-plane token" "$log"; then
        echo "The agent had no control-plane token (it came up without one, or refused to start); the compose token handoff is broken."
        cat "$log"
        cat "docker-compose-tmp.yaml"
        exit 1
    fi
    # The lane's own stop ends a record with 0; any other exit is the
    # record's failure, named after the log's own checks above.
    if [ "$rc" -ne 0 ]; then
        keploy_exited "$rc" "keploy record (iteration ${i}${label:+, json})" "$log"
    fi
    sleep 5
    echo "Recorded test case and mocks for iteration ${i}${label:+ (json)}"
}

for i in {1..2}; do
    do_record_iteration "$i"
done

# shellcheck disable=SC1091
source "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/json-pass-helpers.sh"

if json_pass_supported; then
    for i in {1..2}; do
        do_record_iteration "$i" "--storage-format json"
    done
fi

# Shutdown services before test mode - Keploy should use mocks for dependencies
echo "Shutting down docker compose services before test mode..."
docker compose down
echo "Services stopped - Keploy should now use mocks for dependency interactions"

# Start keploy in test mode.
test_container="echoApp"
rc=0
runs_before="$(test_run_count)"
$REPLAY_BIN test -c 'docker compose up' --containerName "$test_container" --apiTimeout 60 --delay 15 --generate-github-actions=false &> "${test_container}.txt" || rc=$?

if grep "ERROR" "${test_container}.txt"; then
    echo "Error found in pipeline..."
    cat "${test_container}.txt"
    exit 1
fi

if grep "WARNING: DATA RACE" "${test_container}.txt"; then
    echo "Race condition detected in test, stopping pipeline..."
    cat "${test_container}.txt"
    exit 1
fi

if [ "$rc" -ne 0 ]; then
    keploy_exited "$rc" "keploy test" "${test_container}.txt" "$runs_before"
fi

all_passed=true

for i in {0..1}
do
    # Define the report file for each test set
    report_file="./keploy/reports/test-run-0/test-set-$i-report.yaml"

    # Extract the test status
    test_status=$(grep 'status:' "$report_file" | head -n 1 | awk '{print $2}')

    # Print the status for debugging
    echo "Test status for test-set-$i: $test_status"

    # Check if any test set did not pass
    if [ "$test_status" != "PASSED" ]; then
        all_passed=false
        echo "Test-set-$i did not pass."
        break # Exit the loop early as all tests need to pass
    fi
done

# Check the overall test status and exit accordingly
if [ "$all_passed" = true ]; then
    echo "All tests passed (baseline run, no --keep-app-alive)"
else
    cat "${test_container}.txt"
    exit 1
fi

if json_pass_supported; then
    rc=0
    runs_before="$(test_run_count)"
    $REPLAY_BIN test --storage-format json -c 'docker compose up' --containerName "$test_container" --apiTimeout 60 --delay 15 --generate-github-actions=false &> "${test_container}_json.txt" || rc=$?
    if grep "ERROR" "${test_container}_json.txt"; then
        cat "${test_container}_json.txt"
        exit 1
    fi
    if grep "WARNING: DATA RACE" "${test_container}_json.txt"; then
        cat "${test_container}_json.txt"
        exit 1
    fi
    if [ "$rc" -ne 0 ]; then
        keploy_exited "$rc" "keploy test --storage-format json" "${test_container}_json.txt" "$runs_before"
    fi
    if ! json_scan_reports; then
        cat "${test_container}_json.txt"
        exit 1
    fi
    echo "All tests passed (yaml + json)"
else
    echo "All tests passed (yaml only — json pass skipped for compat-matrix cell)"
fi

# ── --keep-app-alive regression coverage (docker-compose cmdType) ───────────
# See gin_mongo/golang-linux.sh for the full rationale. Same shape:
#   - second replay with --keep-app-alive scoped to a single test-set
#     so cross-test-set state bleed (postgres rows recorded during
#     test-set-0 would otherwise leak into test-set-1's expected
#     "before" state when the app survives the boundary) can't trip
#     the assertion
#   - capture the replay exit code AND verify a new test-run-* dir
#     was created — guards against the binary rejecting the flag and
#     re-using the baseline's report dir
#   - same script for all three matrix variants — keploy-latest's
#     missing flag causes a non-zero exit and no new test-run-* dir,
#     so the leg goes red as designed
echo "===== --keep-app-alive regression run ====="
# Wipe any leftover compose state from the baseline run before the
# second one — docker compose up will reuse stopped containers
# otherwise and the new run won't be a clean lifecycle test.
docker compose down -v --remove-orphans >/dev/null 2>&1 || true

prev_report_count=$(test_run_count)

# Reuse the baseline's container name. --containerName in docker-compose
# mode must match a SERVICE name in docker-compose.yml (it isn't a
# rename — keploy looks up the service to attach eBPF to it), so a
# custom name like "echoApp_keep_app_alive" produces a "container not
# found in any of the provided docker-compose files" error before the
# replay even starts.
ka_log="echoApp_keep_app_alive.txt"
replay_status=0
$REPLAY_BIN test -c "docker compose up" \
    --containerName "$test_container" \
    --apiTimeout 60 \
    --delay 15 \
    --keep-app-alive \
    --test-sets test-set-0 \
    --generate-github-actions=false &> "$ka_log" || replay_status=$?

if [ "$replay_status" -ne 0 ]; then
    echo "::error::--keep-app-alive replay failed with exit code ${replay_status}"
    cat "$ka_log"
    exit "$replay_status"
fi

if grep "WARNING: DATA RACE" "$ka_log"; then
    echo "Race condition detected in --keep-app-alive replay, stopping pipeline..."
    cat "$ka_log"
    exit 1
fi

new_report_count=$(test_run_count)
if [ "$new_report_count" -le "$prev_report_count" ]; then
    echo "::error::--keep-app-alive replay did not produce a new test-run-* directory (prev=${prev_report_count}, new=${new_report_count}). Most likely the binary rejected the --keep-app-alive flag."
    cat "$ka_log"
    exit 1
fi

latest_report_dir="$(ls -td ./keploy/reports/test-run-* 2>/dev/null | head -n 1)"
echo "--keep-app-alive report dir: $latest_report_dir"

report_file="$latest_report_dir/test-set-0-report.yaml"
if [ ! -f "$report_file" ]; then
    echo "::error::Missing $report_file"
    cat "$ka_log"
    exit 1
fi
test_status=$(grep 'status:' "$report_file" | head -n 1 | awk '{print $2}')
echo "[--keep-app-alive] Test status for test-set-0: $test_status"
if [ "$test_status" != "PASSED" ]; then
    echo "[--keep-app-alive] Test-set-0 did not pass."
    cat "$ka_log"
    exit 1
fi

echo "All tests passed (--keep-app-alive run)"
exit 0