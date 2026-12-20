# shellcheck shell=bash
# Sourced by the mock lanes. Proven exact-match mode is now the sole default
# (there is no switch-off mode), so only the "on" half runs.
LANE_SWITCH="${MOCK_LANE_SWITCH:-on}"
case "$LANE_SWITCH" in
  on) ;;
  *)
    echo "FAIL: MOCK_LANE_SWITCH=$LANE_SWITCH: only 'on' is supported now that proven mode is the sole default"
    exit 1
    ;;
esac

# half <off|on>: only the "on" half runs now that proven mode is the sole default.
half() {
  [ "$1" = "on" ]
}

# SWITCH_VALUES: single value for the sole default mode.
SWITCH_VALUES=(1)

# Loaded: a lane checks this status and that half is defined.
true
