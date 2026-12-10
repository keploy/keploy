#!/usr/bin/env bash
# go-test-pkg-shard.sh <plan|patterns|run> [options] <pkg> <shard_index> <total_shards>
#
# Deterministically partitions all runnable top-level Test*, Fuzz*, and
# Example* functions of a single Go package into <total_shards> disjoint
# shards, packing known slow tests by Longest Processing Time first (LPT) and
# distributing all remaining current and future tests round-robin so every
# test runs in exactly one shard.
#
# Subcommands:
#   plan     [--list-stdin] <pkg> <shard_index> <total_shards>
#   patterns [--list-stdin] [--max-bytes N] <pkg> <shard_index> <total_shards>
#   run      [--timeout 15m] [--max-bytes 60000] <pkg> <shard_index> <total_shards>
set -euo pipefail
shopt -s inherit_errexit 2>/dev/null || true

usage() {
  echo "usage: $0 <plan|patterns|run> [--list-stdin] [--timeout 15m] [--max-bytes 60000] <pkg> <shard_index> <total_shards>" >&2
  exit 2
}

if [ "$#" -lt 1 ]; then
  usage
fi

cmd="$1"
shift

case "$cmd" in
  plan|patterns|run) ;;
  *) usage ;;
esac

list_stdin=0
timeout_val="15m"
max_bytes=60000

while [ "$#" -gt 0 ]; do
  case "$1" in
    --list-stdin)
      list_stdin=1
      shift
      ;;
    --timeout)
      [ "$#" -ge 2 ] || usage
      timeout_val="$2"
      shift 2
      ;;
    --max-bytes)
      [ "$#" -ge 2 ] || usage
      max_bytes="$2"
      shift 2
      ;;
    --*)
      echo "error: unknown flag '$1'" >&2
      exit 2
      ;;
    *)
      break
      ;;
  esac
done

if [ "$#" -ne 3 ]; then
  usage
fi

pkg="$1"
shard="$2"
total="$3"

if [ -z "$pkg" ]; then
  echo "error: package must not be empty" >&2
  exit 2
fi

if ! [[ "$shard" =~ ^[0-9]+$ ]] || ! [[ "$total" =~ ^[0-9]+$ ]]; then
  echo "error: shard_index ($shard) and total_shards ($total) must be non-negative integers" >&2
  exit 2
fi

if [ "$total" -lt 1 ] || [ "$shard" -ge "$total" ]; then
  echo "error: require 0 <= shard_index ($shard) < total_shards ($total)" >&2
  exit 2
fi

if ! [[ "$max_bytes" =~ ^[0-9]+$ ]] || [ "$max_bytes" -lt 256 ] || [ "$max_bytes" -gt 120000 ]; then
  echo "error: --max-bytes ($max_bytes) must be an integer in [256, 120000]" >&2
  exit 2
fi

if ! [[ "$timeout_val" =~ ^[1-9][0-9]*(s|m|h)$ ]]; then
  echo "error: --timeout ($timeout_val) must match <positive-int><s|m|h>" >&2
  exit 2
fi

if [ "$cmd" = "run" ] && [ "$list_stdin" -eq 1 ]; then
  echo "error: --list-stdin is not valid with 'run'" >&2
  exit 2
fi

# Known slowest top-level tests per split package in "<milliseconds>:<name>"
# order, longest-first (measured under `go test -race -count=1 -json` on
# a542c081bf). Absent or renamed entries are skipped; all remaining tests are
# distributed round-robin so every current and future test lands in exactly
# one shard.
heavy_tests=()
case "$pkg" in
  go.keploy.io/server/v3/pkg/agent/proxy|./pkg/agent/proxy)
    heavy_tests=(
      "66340:TestNoParserLogsTheTrafficItRecordsOrReplays"
      "60030:TestMySQLProbeBranchRoutesByShouldRecordViaSupervisor"
      "42740:TestHTTPRecordLearnDifferentialCorpus"
      "42520:TestAKeyedLaxReadAnswersAsTheWholeRead"
      "26890:TestAPooledConnectionKeepsBeingAnsweredAfterATestBoundary"
      "13560:TestAKeyedStrictReadAnswersAsTheWholeRead"
      "12390:TestCompactDiskAndKeyIndex_OneMillionEntriesBoundedRAM"
      "9880:TestMockManager_PerTestRestageNeverShowsEmptyTiers"
      "8280:TestReplay_ThroughTheProxyAMarkedHoldOutlastsTheAppsFIN"
      "7930:TestReadThroughStore_PreservesAllServableMocksOver32MiB"
      "6530:TestRecordViaSupervisor_AParserBehindAtTheStopOnAStarvedAgentKeepsEveryRequest"
      "5910:TestACallInATestCasesGapIsLearnedThroughTheRoundAsOneAfterItsRequest"
      "5280:TestReplay_ARetainedHeldRecordingKeepsOneConnectionHowEverOftenItIsAsked"
      "5010:TestOpportunisticTLSIntercept_NonTLS_PeerBlockedInWriteStillReturns"
      "5000:TestReplayWithheldHandshake_ForwardsBytesAndBoundsTheWrite"
      "4610:TestAKeyedExactBodyPassAnswersAsTheWholeRead"
      "4280:TestWaitForOther_DrainsResultPublishedBeforeGoroutineExit"
      "4040:TestEveryRegisteredParsersRecorderStampsEachMocksRequestTime"
      "3210:TestPass1AbsentHeaderFallback_OpenAtStopKeepsStrictFirst"
      "3210:TestExpectContinue_CloseRefusalWithTrailingBody_NoOrphanSpan"
      "3190:TestWindowRewindsTierReadHoldsTheCountAgainstAWindowOnlyMove"
      "3050:TestWindowedLookupSeesAMockMovedToAnotherID"
      "2930:TestAPerTestReadOfATestThatOwnsManyRecordingsCostsTheSameAtAnySize"
      "2620:TestSniffAndRelayLoop_PublishesVerdictEvenWhenCancelled"
      "2420:TestReadThroughMemo_EnforcesMaxBytesCapWithoutDroppingMocks"
      "2340:TestATierReadIsTheWalkOfEveryValueUnderRandomChanges"
      "2310:TestRecordViaSupervisor_TrafficAfterAnIdleCloseOpensNoSpanAsTheRecordingStops"
      "2040:TestStagingDoesNotRaceWithHitCounting"
      "2010:TestThreeTierSeedingDoesNotInvertTheHitMuLockOrder"
      "2010:TestOpportunisticTLSIntercept_NonTLS_BudgetExhaustedWithIdlePeer_KeepsRelaying"
      "2010:TestAHiddenApplicationSocketIsUnknownNotGone"
    )
    ;;
  go.keploy.io/server/v3/pkg/agent/proxy/integrations/http|./pkg/agent/proxy/integrations/http)
    heavy_tests=(
      "130570:TestAnsweredCallsHoldNoBody"
      "22940:TestAnswerStreaming_MatchesMainByteForByte"
      "18020:TestSchemaMatchPicksWhatMainPicks"
      "16390:TestAnswerStreaming_CompressedBoundedAllocAndHeap"
      "15830:TestTheHintOffersOnlyNoiseThatMakesTheCallMatch"
      "15390:TestAnswersAreMainsAnswers"
      "13220:TestHTTPWindowBackstop_GiantCohortEdgeCases_ZeroResident_HasVar_ExactView_Cursor_And_StreamLax"
      "12090:TestARankingHoldsOneRecordingAtATime"
      "10010:TestRecordV2_FaultAfterTheHeadNotRecordedAtAHoleOrAStop"
      "9960:TestReplay_AHalfClosedAppsHeldAnswerIsHeldPastItsFIN"
      "9430:TestAnOwnedIndexedStrictMatchIsTheOneAReadGives"
      "7900:TestRecordV2_PartialBodyHeldAtStopRecordedAndServedOnceThenHeadOnly"
      "6490:TestDecodeHTTPServesACompressedAnswerTheAppStoppedReadingWithNoStreamEnd"
      "6430:TestHTTP1RearmWithNewVersionIsHeld"
      "6070:TestAHoldOfAnAppThatEndedItsSideFirstOutlastsItsFIN"
      "5510:TestHTTPWindowBackstop_CoarseFallback_ConsumeOutside_And_ExactSequenceExhaustion"
      "5320:TestAHeldAnswerGoesOutFramedAsSentAndNothingAfterIt"
      "5020:TestHeldAnswer_WrittenAtOnce"
      "4860:TestAHoldPastTheFINEndsWhenItsRecordingIsServedAgain"
      "4280:TestAbandonedCallsLeaveNothingBehind"
      "4270:TestHTTPWindowBackstop_GiantCohort_FailureModesA_B_And_StartupOrder"
      "4120:TestRecordV2_OpenAtStopAfterHeadAtProcessExit"
      "3960:TestDriftingRowsAreToldApartByTheirCount"
      "3770:TestDecodeHTTPServesAnAnswerTheAppStoppedReadingWithoutItsEnd"
      "3630:TestRecordV2_ARecordOneRepresentativeTheManagerDropsIsRecordedAgain"
      "3550:TestHTTPWindow_MainSemantics"
      "3300:TestReplayFault_TheApplicationSeesWhatItSawAtRecord"
      "3030:TestDecodeHTTPAnswersExpectContinueOnlyWhenTheClientWaits"
      "2810:TestRecordV2_AWatchReArmedShortlyBeforeTheStopIsOpenAtStop"
      "2540:TestAnswerStreaming_CompressedReusedMocksCachedByEncodedSize"
      "2430:TestLearnMatchACallThatWaitedIsDecidedInItsOwnTestsRound"
      "2350:TestLearnMatchACallInTheGapIsLearnedAsOneAfterTheRequest"
      "2270:TestRecordedBodyType_SeparateWeakCacheAndDefaultModeHeap"
      "2120:TestRecordV2_OpenAtStopAfterHeadViaStopBegunAtBeforeNoteStop"
      "2000:TestPass1AbsentHeaderFallback_GiantCoarseKeepsStrictFirst"
    )
    ;;
  go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer|./pkg/agent/proxy/integrations/mysql/replayer)
    heavy_tests=(
      "176890:TestPass2Window_OneMillionMocks_DistributedAndGiantCohort"
      "165710:TestPass2Window_LargeSuite_582Tests_126kMocks"
      "13520:TestFirstPassesServeWhatTheFullScanServes"
      "5030:TestARolledOverSetAloneAnswersAPrepareMadeBeforeItsCut"
      "3970:TestPass2Window_StuckInFlightBoundarySameResults"
      "2750:TestReadSQLLiteralsWalksInTheShapesOrder"
      "2570:TestMySQLAnswersRacingTheNextTestKeepItsPlaces"
      "2200:TestPass2Window_Differential_1MiB_Vs_Unlimited_MultiProtocol_And_GiantCohorts"
      "1360:TestMatchCommand_InWindowPassServesWhatTheFullScanServes"
      "1170:TestExactServingOwnedSetCommandCosts"
      "1060:TestReplayOfPartlyParsedDDLWritesNoFileAndPrintsNoStatement"
    )
    ;;
esac

extract_runnable_tests() {
  # Keep only runnable top-level Test*, Fuzz*, and Example* symbols; ignore
  # Benchmark* (not run by `go test` without -bench) and blank lines; fail
  # closed on unexpected output.
  awk '
    /^[[:space:]]*$/ { next }
    /^Benchmark[^[:space:]]*$/ { next }
    /^(Test|Fuzz|Example)[^[:space:]]*$/ { print $1; next }
    {
      printf "error: unexpected symbol line in test list: %s\n", $0 > "/dev/stderr"
      exit 1
    }
  ' | LC_ALL=C sort -u
}

select_shard_tests() {
  local raw="$1"
  local extracted
  extracted="$(printf '%s\n' "$raw" | extract_runnable_tests)" || return 1
  if [ -z "$extracted" ]; then
    echo "error: discovered zero runnable tests for $pkg" >&2
    exit 1
  fi
  local -a all_tests=()
  mapfile -t all_tests <<< "$extracted"

  local -A present=()
  local t
  for t in "${all_tests[@]}"; do
    present["$t"]=1
  done

  local -a load=()
  local i
  for ((i = 0; i < total; i++)); do
    load[i]=0
  done

  local -A assigned_heavy=()
  local entry ms name best_s
  for entry in "${heavy_tests[@]}"; do
    ms="${entry%%:*}"
    name="${entry#*:}"
    if [ -n "${present[$name]+x}" ] && [ -z "${assigned_heavy[$name]+x}" ]; then
      assigned_heavy["$name"]=1
      best_s=0
      for ((i = 1; i < total; i++)); do
        if [ "${load[i]}" -lt "${load[best_s]}" ]; then
          best_s="$i"
        fi
      done
      load[best_s]=$((load[best_s] + ms))
      if [ "$best_s" -eq "$shard" ]; then
        printf '%s\n' "$name"
      fi
    fi
  done

  local rest_pos=0
  for t in "${all_tests[@]}"; do
    if [ -n "${assigned_heavy[$t]+x}" ]; then
      continue
    fi
    if [ $((rest_pos % total)) -eq "$shard" ]; then
      printf '%s\n' "$t"
    fi
    rest_pos=$((rest_pos + 1))
  done
}

build_patterns() {
  local -a tests=("$@")
  local cur=""
  local t cand
  for t in "${tests[@]}"; do
    if [ $(( ${#t} + 4 )) -gt "$max_bytes" ]; then
      echo "error: test name '$t' exceeds --max-bytes ($max_bytes)" >&2
      exit 1
    fi
    if [ -z "$cur" ]; then
      cur="$t"
    else
      cand="${cur}|${t}"
      if [ $(( ${#cand} + 4 )) -gt "$max_bytes" ]; then
        printf '^(%s)$\n' "$cur"
        cur="$t"
      else
        cur="$cand"
      fi
    fi
  done
  if [ -n "$cur" ]; then
    printf '^(%s)$\n' "$cur"
  fi
}

if [ "$cmd" = "plan" ] || [ "$cmd" = "patterns" ]; then
  if [ "$list_stdin" -eq 1 ]; then
    raw_list="$(cat)"
  else
    raw_list="$(go test -list '.*' "$pkg" | grep -vE '^(ok|\?)[[:space:]]')"
  fi
  shard_out="$(select_shard_tests "$raw_list")"
  if [ -z "$shard_out" ]; then
    echo "error: shard $shard/$total of $pkg resolved zero tests" >&2
    exit 1
  fi
  mapfile -t shard_tests <<< "$shard_out"
  if [ "$cmd" = "plan" ]; then
    printf '%s\n' "${shard_tests[@]}"
  else
    build_patterns "${shard_tests[@]}"
  fi
  exit 0
fi

# cmd == run: compile the -race test binary once, discover runnable tests from
# it, partition deterministically, and execute anchored batches from pkg_dir.
pkg_dir="$(go list -f '{{.Dir}}' "$pkg")"
if [ -z "$pkg_dir" ] || [ ! -d "$pkg_dir" ]; then
  echo "error: could not resolve directory for package $pkg" >&2
  exit 1
fi

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT
test_bin="$tmp_dir/pkg.test"

go test -race -c -o "$test_bin" "$pkg"
raw_list="$("$test_bin" -test.list '.*')"
shard_out="$(select_shard_tests "$raw_list")"
if [ -z "$shard_out" ]; then
  echo "error: shard $shard/$total of $pkg resolved zero tests" >&2
  exit 1
fi
mapfile -t shard_tests <<< "$shard_out"

patterns_out="$(build_patterns "${shard_tests[@]}")"
if [ -z "$patterns_out" ]; then
  echo "error: shard $shard/$total of $pkg produced zero test patterns" >&2
  exit 1
fi
mapfile -t patterns <<< "$patterns_out"

printf 'Race-proxy package %s shard %s/%s (%d tests in %d batch(es)):\n' \
  "$pkg" "$shard" "$total" "${#shard_tests[@]}" "${#patterns[@]}"

rc=0
batch_idx=0
for pat in "${patterns[@]}"; do
  batch_idx=$((batch_idx + 1))
  printf '  batch %d/%d (pattern %d bytes)\n' "$batch_idx" "${#patterns[@]}" "${#pat}"
  if ! ( cd "$pkg_dir" && "$test_bin" -test.count=1 -test.timeout="$timeout_val" -test.paniconexit0 -test.run "$pat" ); then
    echo "FAIL: $pkg shard $shard/$total batch $batch_idx/${#patterns[@]} failed" >&2
    rc=1
  fi
done
exit "$rc"
