#!/bin/bash

# Standard Keploy test script pattern

# keploy runs under sudo, which hands it only the variables its command line
# names (sudo-rs, Ubuntu 26.04's sudo, ignores -E): SUDO_ENV names the
# switches a workflow sets for keploy, each only while it is set.
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1

source $GITHUB_WORKSPACE/.github/workflows/test_workflow_scripts/test-iid.sh

# Function to cleanup any remaining keploy processes
cleanup_keploy() {
    echo "Cleaning up any remaining keploy processes..."
    local pids=$(pgrep keploy)
    if [ -n "$pids" ]; then
        echo "Found keploy processes: $pids"
        echo "$pids" | xargs -r sudo kill -9 2>/dev/null || true
        sleep 1
        if pgrep keploy >/dev/null; then
            echo "Warning: Some keploy processes may still be running"
            pgrep keploy | xargs -r sudo kill -9 2>/dev/null || true
        else
            echo "All keploy processes cleaned up successfully"
        fi
    else
        echo "No keploy processes found to cleanup"
    fi
}

# Set trap to cleanup on script exit
trap cleanup_keploy EXIT

# Install dependencies if not already present
pip3 install flask

# remove old keploy folder and reports to ensure fresh start
rm -rf keploy/ reports/

# Record Test Cases
echo "Starting Recording with $RECORD_BIN..."
sudo env "PATH=$PATH" "${SUDO_ENV[@]}" $RECORD_BIN record -c "python3 app.py" &
KEPLOY_PID=$!

# Wait for app to be ready
sleep 10
until curl -fsS http://127.0.0.1:5000/user/profile >/dev/null; do
    echo "Waiting for app to start..."
    sleep 3
done

# Generate Traffic
echo "Generating Traffic using check-endpoints.py..."
python3 check-endpoints.py
sleep 5 # Allow time for recordings to flush

# Stop Recording gracefully
echo "Stopping record session (PID: $KEPLOY_PID)..."
sudo kill $KEPLOY_PID || true
wait $KEPLOY_PID 2>/dev/null || true
sleep 2

echo "=== Recorded Data Structure ==="
ls -R keploy/

# Run Schema Match Test
echo "Starting Schema Verification Test with $REPLAY_BIN..."
set +e
OUTPUT=$(sudo env "PATH=$PATH" "${SUDO_ENV[@]}" $REPLAY_BIN test -c "python3 app-test.py" --schema-match --delay 10 2>&1)
EXIT_CODE=$?
set -e

echo "=== Test Output ==="
echo "$OUTPUT"

# Verification Logic (7 standard passes + 5 intentional fails)
# Failed test cases:
# - test-4: missing feature_flags
# - test-5: matrix type mismatch
# - test-6: mixed_array hierarchy mismatch
# - test-11: complex/user (id type + missing phone)
# - test-12: complex/product (specs type + dimensions type)
PASS_COUNT=$(echo "$OUTPUT" | grep -c "Testrun passed" || true)
FAIL_COUNT=$(echo "$OUTPUT" | grep -c "Testrun failed" || true)

# In proven mode --schema-match is ignored and every response field is asserted,
# so 5 unchanged tests pass and 8 changed tests fail. When replaying against a
# pre-flip `latest` release (still exposing --must-pass), --schema-match passes
# the 3 schema-compatible value/additive changes (8 pass and 5 fail).
EXP_PASS=5
EXP_FAIL=8
if "$REPLAY_BIN" test --help 2>&1 | grep -q -- '--must-pass'; then
    EXP_PASS=8
    EXP_FAIL=5
fi
echo "------------------------------------------------"
echo "Results Summary: $PASS_COUNT PASSED, $FAIL_COUNT FAILED"
echo "Expected Results: $EXP_PASS PASSED, $EXP_FAIL FAILED"
echo "------------------------------------------------"

if [ "$PASS_COUNT" -ne "$EXP_PASS" ] || [ "$FAIL_COUNT" -ne "$EXP_FAIL" ]; then
    echo "❌ FAILURE: Unexpected test results."
    echo "Expected $EXP_PASS PASSED and $EXP_FAIL FAILED, but got $PASS_COUNT PASSED and $FAIL_COUNT FAILED."
    exit 1
fi
echo "✅ SUCCESS: Schema match logic and side-by-side visualization verified."

# Supplemental json-format pass: re-record + re-run schema-match in a
# scratch directory so the existing 8/5 assertion above is unaffected.
# Gated on both binaries supporting --storage-format json.
# shellcheck disable=SC1091
source "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/json-pass-helpers.sh"

if json_pass_supported; then
    echo "Running json-format schema-match pass (scratch path)..."
    rm -rf keploy_json/
    sudo env "PATH=$PATH" "${SUDO_ENV[@]}" $RECORD_BIN record --storage-format json --path ./keploy_json -c "python3 app.py" &
    KEPLOY_PID=$!
    sleep 10
    until curl -fsS http://127.0.0.1:5000/user/profile >/dev/null; do
        echo "Waiting for app to start..."
        sleep 3
    done
    python3 check-endpoints.py
    sleep 5
    sudo kill $KEPLOY_PID || true
    wait $KEPLOY_PID 2>/dev/null || true
    sleep 2

    set +e
    OUTPUT_JSON=$(sudo env "PATH=$PATH" "${SUDO_ENV[@]}" $REPLAY_BIN test --storage-format json --path ./keploy_json -c "python3 app-test.py" --schema-match --delay 10 2>&1)
    set -e
    PASS_COUNT_JSON=$(echo "$OUTPUT_JSON" | grep -c "Testrun passed" || true)
    FAIL_COUNT_JSON=$(echo "$OUTPUT_JSON" | grep -c "Testrun failed" || true)
    echo "JSON results: $PASS_COUNT_JSON PASSED, $FAIL_COUNT_JSON FAILED (expected $EXP_PASS/$EXP_FAIL)"
    if [ "$PASS_COUNT_JSON" -ne "$EXP_PASS" ] || [ "$FAIL_COUNT_JSON" -ne "$EXP_FAIL" ]; then
        echo "❌ FAILURE: json-format schema-match counts don't match yaml ($PASS_COUNT_JSON/$FAIL_COUNT_JSON vs $EXP_PASS/$EXP_FAIL)"
        echo "$OUTPUT_JSON"
        exit 1
    fi
    echo "✅ json-format schema-match counts match yaml."
fi
exit 0
