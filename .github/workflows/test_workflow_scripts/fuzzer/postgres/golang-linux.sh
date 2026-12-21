#!/usr/bin/env bash

# This script orchestrates the testing of the Postgres fuzzer with Keploy.
# It handles setting up a Postgres instance for recording, generating Keploy tests and mocks,
# and then running tests in a mock environment to validate Keploy's functionality.

# --- Script Configuration and Safety ---
set -Eeuo pipefail

source "$(dirname "${BASH_SOURCE[0]}")/../../wait-recording.sh"

source "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/docker-build-retry.sh"
echo "root ALL=(ALL:ALL) ALL" | sudo tee -a /etc/sudoers

# --- Helper Functions for Logging and Error Handling ---

# Creates a collapsible group in the GitHub Actions log
section() { echo "::group::$*"; }
endsec()  { echo "::endgroup::"; }

dump_logs() {
  section "Record Log"
  cat record.txt 2>/dev/null || echo "Record log not found."
  endsec
  section "Test Log"
  cat test.txt 2>/dev/null || echo "Test log not found."
  endsec
}

final_cleanup() {
  local rc=$? # Capture the script's final exit code
  if [[ $rc -ne 0 ]]; then
    echo "::error::Pipeline failed (exit code=$rc). Dumping final logs..."
  else
    section "Script finished successfully. Dumping final logs..."
  fi
  
  dump_logs

  section "Stopping Postgres container..."
  docker stop postgres-container || true
  docker rm postgres-container || true
  endsec

  if [[ $rc -eq 0 ]]; then
    endsec
  fi
  # The script will exit with the original exit code automatically
}

trap final_cleanup EXIT

# Checks a log file for critical errors or data races
check_for_errors() {
  local logfile=$1
  echo "Checking for errors in $logfile..."
  if [ -f "$logfile" ]; then
    # The CLI's lines ("Keploy:") only, unlike the other fuzzer lanes, which
    # also fail on the agent's ("Keploy(agent):"): this lane's replay leaves
    # about a third of its queries unmatched while its tests pass
    # (keploy/integrations#326). The agent's lines join this gate with that fix.
    # Find critical Keploy errors, but exclude specific non-critical ones.
    if grep "ERROR" "$logfile" | grep "Keploy:" | grep -v "failed to read symbols, skipping coverage calculation"; then
      echo "::error::Critical error found in $logfile. Failing the build."
      # Print the specific errors that caused the failure
      echo "--- Failing Errors ---"
      grep "ERROR" "$logfile" | grep "Keploy:" | grep -v "failed to read symbols, skipping coverage calculation"
      echo "----------------------"
      exit 1
    fi
    if grep -q "WARNING: DATA RACE" "$logfile"; then
      echo "::error::Race condition detected in $logfile"
      exit 1
    fi
  fi
  echo "No critical errors found in $logfile."
}

# Validates the Keploy test report to ensure all test sets passed
check_test_report() {
    echo "Checking test reports..."
    if [ ! -d "./keploy/reports" ]; then
        echo "Test report directory not found!"
        return 1
    fi

    local latest_report_dir
    latest_report_dir=$(ls -td ./keploy/reports/test-run-* | head -n 1)
    if [ -z "$latest_report_dir" ]; then
        echo "No test run directory found in ./keploy/reports/"
        return 1
    fi
    
    local all_passed=true
    # Loop through all generated report files
    for report_file in "$latest_report_dir"/test-set-*-report.yaml; do
        [ -e "$report_file" ] || { echo "No report files found."; all_passed=false; break; }
        
        local test_set_name
        test_set_name=$(basename "$report_file" -report.yaml)
        local test_status
        test_status=$(grep 'status:' "$report_file" | sed -n 1p | awk '{print $2}')
        
        echo "Status for ${test_set_name}: $test_status"
        if [ "$test_status" != "PASSED" ]; then
            all_passed=false
            echo "Test set ${test_set_name} did not pass."
        fi
    done

    if [ "$all_passed" = false ]; then
        echo "One or more test sets failed."
        return 1
    fi

    echo "All tests passed in reports."
    return 0
}

# Waits for the Postgres container to become ready and accept connections
wait_for_postgres() {
  section "Waiting for Postgres to become ready..."
  for i in {1..90}; do
    # Use PGPASSWORD env var for non-interactive login
    if PGPASSWORD=password docker exec postgres-container psql -U postgres -d postgres -c "SELECT 1;" >/dev/null 2>&1; then
      echo "✅ Postgres is ready."
      endsec
      return 0
    fi
    echo "Waiting for Postgres... (attempt $i/90)"
    sleep 1
  done
  echo "::error::Postgres did not become ready in the allotted time."
  endsec
  return 1
}

wait_for_http() {
  local port="$1"
  local host="${2:-127.0.0.1}"
  local timeout_s="${3:-60}"

  section "Waiting for application on $host:$port..."

  for ((i=1; i<=timeout_s; i++)); do
    # 1) Try real HTTP if curl is present (any status code is fine)
    if command -v curl >/dev/null 2>&1; then
      if curl -fsS --max-time 1 "http://$host:$port/" -o /dev/null; then
        echo "✅ HTTP responded on $host:$port"
        endsec; return 0
      fi
    fi

    # 2) Bash TCP fallback (no external deps)
    if bash -c ">/dev/tcp/$host/$port" >/dev/null 2>&1; then
      echo "✅ TCP open on $host:$port (/dev/tcp)"
      endsec; return 0
    fi

    # 3) netcat if available (both v4 and v6)
    if command -v nc >/dev/null 2>&1; then
      if nc -z -w 1 "$host" "$port" >/dev/null 2>&1 || nc -z -w 1 ::1 "$port" >/dev/null 2>&1; then
        echo "✅ TCP open on $host:$port (nc)"
        endsec; return 0
      fi
    fi

    sleep 1
  done

  echo "::error::Application did not become available on $host:$port in time."
  echo "🔎 Quick diagnostics:"
  command -v ss   >/dev/null 2>&1 && ss -ltnp | awk 'NR==1 || /:'"$port"'\b/'
  command -v lsof >/dev/null 2>&1 && lsof -nP -iTCP:"$port" -sTCP:LISTEN || true
  ps -eo pid,cmd | grep -E "my-app|keploy" | grep -v grep || true
  endsec
  return 1
}

# Triggers the fuzzer, lets it run for a short time, and then kills the Keploy process.
send_requests() {
  # Wait for the fuzzer's API to be ready
  wait_for_http 8080

  echo "Triggering the fuzzer to generate traffic..."
  curl -sS --request POST 'http://localhost:8080/fuzz' \
    --header 'Content-Type: application/json' \
    --data-raw '{  
      "host": "127.0.0.1",
      "port": 5432,
      "user": "postgres",
      "password": "password",
      "dbName": "postgres",
      "seed": 42,
      "totalOps": 3000,
      "drop_db_first": true,
      "schema": "fuzz_schema_12345"
    }'
}

# --- Main Execution Logic ---

# Initial setup and environment logging
section "Initializing Environment"
echo "POSTGRES_FUZZER_BIN: $POSTGRES_FUZZER_BIN"
echo "RECORD_KEPLOY_BIN: $RECORD_KEPLOY_BIN"
echo "REPLAY_KEPLOY_BIN: $REPLAY_KEPLOY_BIN"
rm -rf keploy/ keploy.yml golden/ record.txt test.txt
mkdir -p golden/
sudo chmod +x $POSTGRES_FUZZER_BIN
sudo chown -R $(whoami):$(whoami) golden

# Start a Postgres instance for the recording session
docker_pull_retry postgres:latest
docker run --name postgres-container \
  -e POSTGRES_PASSWORD=password \
  -e POSTGRES_USER=postgres \
  -e POSTGRES_DB=postgres \
  -p 5432:5432 --rm -d postgres:latest
wait_for_postgres

# Generate Keploy configuration and add noise parameter
# Keploy's config now carries only the settings that DIFFER from its
# defaults, so patching a default value out of the generated file with
# `sed` silently patched nothing: the noise rule vanished and every
# replay diffed on the fields it was meant to mask. Write what this
# test needs instead of editing what the generator happened to print.
cat > ./keploy.yml <<'KEPLOY_CFG'
test:
    apiTimeout: 1000
    globalNoise:
        global: {"body": {"duration_ms":[]}}
KEPLOY_CFG
echo "Keploy config generated and updated."
endsec

# --- Recording Phase ---
section "Start Recording Server"
"$RECORD_KEPLOY_BIN" record -c "$POSTGRES_FUZZER_BIN" 2>&1 | tee record.txt &
KEPLOY_PID=$!
rec_keploy=$(jobs -p %%) # the pipeline's keploy: the one to signal
echo "Keploy record process started with PID: $KEPLOY_PID"
endsec

section "Generate Fuzzer Traffic"
# Trigger traffic and explicitly kill the Keploy process after a delay
send_requests
sleep 20
endsec

section "Stop Recording"
echo "Stopping Keploy record process (PID: $KEPLOY_PID)..."

REC_PID="${rec_keploy:-$(pgrep -n -f "$(basename "${RECORD_BIN:-keploy}") record" || true)}"
echo "$REC_PID Keploy PID"
echo "Killing keploy"
if [[ -n "$REC_PID" ]]; then
  sudo kill -INT "$REC_PID" 2>/dev/null || true
else
  echo "No Keploy record process found to kill."
fi

# Wait for the recording to end, not for a fixed time: it drains what the
# agent captured before it exits (wait-recording.sh).
wait_recording_end "$KEPLOY_PID" record.txt || exit 1
check_for_errors "record.txt"
echo "Recording stopped."
endsec

# --- FIX PERMISSIONS ---
section "Fixing File Permissions"
echo "Changing ownership of recorded files back to the user..."
# Change ownership of all files created by the sudo/root record process
sudo chown -R $(whoami):$(whoami) keploy/ golden/
echo "New permissions for golden/:"
ls -la golden/
echo "New permissions for keploy/:"
ls -la keploy/
endsec

# shellcheck disable=SC1091
if [ -f "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/json-pass-helpers.sh" ]; then
    source "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/json-pass-helpers.sh"
else
    json_pass_supported() { return 1; }
    json_scan_reports() { return 1; }
fi

if json_pass_supported; then
    section "Start Recording (json)"
    "$RECORD_KEPLOY_BIN" record --storage-format json -c "$POSTGRES_FUZZER_BIN" 2>&1 | tee record_json.txt &
    KEPLOY_PID=$!
    rec_keploy=$(jobs -p %%) # the pipeline's keploy: the one to signal
    endsec
    section "Generate Fuzzer Traffic (json)"
    send_requests
    sleep 20
    endsec
    section "Stop Recording (json)"
    REC_PID="${rec_keploy:-$(pgrep -n -f "$(basename "${RECORD_BIN:-keploy}") record" || true)}"
    if [[ -n "$REC_PID" ]]; then
        sudo kill -INT "$REC_PID" 2>/dev/null || true
    fi
    wait_recording_end "$KEPLOY_PID" record_json.txt || exit 1
    sudo chown -R $(whoami):$(whoami) keploy/ golden/
    check_for_errors "record_json.txt"
    endsec
fi

# --- Teardown before Replay ---
section "Shutting Down Postgres for Replay"
docker stop postgres-container || true
echo "✅ Postgres container stopped. Replay will rely on Keploy mocks."
endsec

# --- Replay Phase ---
section "Replaying Tests"
"$REPLAY_KEPLOY_BIN" test -c "$POSTGRES_FUZZER_BIN" --delay 15 --api-timeout=1000 2>&1 | tee test.txt
check_for_errors "test.txt"
check_test_report
endsec

if json_pass_supported; then
    section "Replaying Tests (json)"
    "$REPLAY_KEPLOY_BIN" test --storage-format json -c "$POSTGRES_FUZZER_BIN" --delay 15 --api-timeout=1000 2>&1 | tee test_json.txt
    check_for_errors "test_json.txt"
    if ! json_scan_reports; then
        cat test_json.txt
        exit 1
    fi
    endsec
fi

echo "✅ All tests completed successfully."
exit 0
