package dynamicval

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"sync"
	"testing"
	"time"
)

func testRepeatHash(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func repeatN(val string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = val
	}
	return out
}

func seqUUIDs(seed string, n int) []string {
	out := make([]string, n)
	for i := 0; i < n; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", seed, i+1)))
		sum[6] = (sum[6] & 0x0f) | 0x40 // RFC 4122 version 4
		sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant 10xx
		h := hex.EncodeToString(sum[:16])
		out[i] = h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	}
	return out
}

func seqNumbers(start, n int) []string {
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = fmt.Sprintf("%d", start+i)
	}
	return out
}

func alternating(a, b string, total int) []string {
	out := make([]string, total)
	for i := 0; i < total; i++ {
		if i%2 == 0 {
			out[i] = a
		} else {
			out[i] = b
		}
	}
	return out
}

func appendAll(parts ...[]string) []string {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	out := make([]string, 0, total)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// TestClassifyAndDecideRepeatValue_Table exercises all six repeat-value rule
// rows (1: single constant ID across recordings, 2: two/three all-repeating
// IDs with zero singletons, 3: 901+9 mixed repeating customer, 4: 10+10 mixed
// repeating+singletons, 5: all-distinct across multiple recordings, 6: single
// distinct UUID recorded once at startup) plus format gating (ordinary numbers
// and words always AsBefore; UUID/ULID/16+hex/lock-owner admitted), data-answer
// AsBefore, and boundary variants across slice, summary, and streaming APIs.
func TestClassifyAndDecideRepeatValue_Table(t *testing.T) {
	const (
		bootUUID   = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		bootUUID2  = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		bootUUID3  = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
		newUUID    = "c9bf9e57-1685-4c89-bafb-ff5af830be8a"
		hexID1     = "a1b2c3d4e5f60718"
		hexID2     = "9f8e7d6c5b4a3210"
		newHexID   = "f3a81c4e9b207d65"
		custNum1   = "1001"
		custNum2   = "1002"
		newCustNum = "2002"
	)
	row3Singletons := seqUUIDs("row3-singletons", 9)

	rows := []struct {
		name          string
		field         string
		recorded      []string
		answerHasData bool
		live          string
		wantKind      RepeatValueKind
		wantAction    RepeatValueAction
		wantDistinct  int
		wantRepeated  int
		wantTotal     int
		skipHashCheck bool
	}{
		// Canonical Row 1: 1 app-made ID, always the same (bare receipt) -> confirm.
		{
			name:          "row1_one_id_always_same_uuid_7_new_live",
			recorded:      repeatN(bootUUID, 7),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionConfirmAppMade,
			wantDistinct:  1,
			wantRepeated:  1,
			wantTotal:     7,
		},
		{
			name:          "row1_one_id_always_same_uuid_recorded_live",
			recorded:      repeatN(bootUUID, 7),
			answerHasData: false,
			live:          bootUUID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionRecorded,
			wantDistinct:  1,
			wantRepeated:  1,
			wantTotal:     7,
		},
		{
			name:          "row1_one_id_always_same_large_902_uuid_new_live",
			recorded:      repeatN(bootUUID, 902),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionConfirmAppMade,
			wantDistinct:  1,
			wantRepeated:  1,
			wantTotal:     902,
		},
		{
			name:          "row1_one_id_always_same_16hex_new_live",
			recorded:      repeatN(hexID1, 20),
			answerHasData: false,
			live:          newHexID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionConfirmAppMade,
			wantDistinct:  1,
			wantRepeated:  1,
			wantTotal:     20,
		},
		{
			name:          "row1_one_id_always_same_lock_owner_container_id_new_live",
			field:         "locked_by",
			recorded:      repeatN("a1b2c3d4e5f6", 20),
			answerHasData: false,
			live:          "9f8e7d6c5b4a",
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionConfirmAppMade,
			wantDistinct:  1,
			wantRepeated:  1,
			wantTotal:     20,
		},
		{
			name:          "row1_one_uuid_recorded_but_non_app_live_number_is_as_before",
			recorded:      repeatN(bootUUID, 20),
			answerHasData: false,
			live:          newCustNum,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  1,
			wantRepeated:  1,
			wantTotal:     20,
			skipHashCheck: true,
		},

		// Canonical Row 2: 2+ app-made IDs, each many times (zero singletons) -> confirm.
		{
			name:          "row2_two_ids_alternating_each_many_times_uuid_new_live",
			recorded:      alternating(bootUUID, bootUUID2, 20),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionConfirmAppMade,
			wantDistinct:  2,
			wantRepeated:  2,
			wantTotal:     20,
		},
		{
			name:          "row2_two_ids_alternating_recorded_live_recorded",
			recorded:      alternating(bootUUID, bootUUID2, 20),
			answerHasData: false,
			live:          bootUUID2,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionRecorded,
			wantDistinct:  2,
			wantRepeated:  2,
			wantTotal:     20,
		},
		{
			name:          "row2_two_ids_restart_blocks_16hex_new_live",
			recorded:      appendAll(repeatN(hexID1, 10), repeatN(hexID2, 10)),
			answerHasData: false,
			live:          newHexID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionConfirmAppMade,
			wantDistinct:  2,
			wantRepeated:  2,
			wantTotal:     20,
		},
		{
			name:          "row2_three_pods_each_repeating_zero_singletons_new_live",
			recorded:      appendAll(repeatN(bootUUID, 7), repeatN(bootUUID2, 7), repeatN(bootUUID3, 7)),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionConfirmAppMade,
			wantDistinct:  3,
			wantRepeated:  3,
			wantTotal:     21,
		},

		// Canonical Row 3: 1 customer 901 times, 9 others once -> refuse never-recorded.
		{
			name:          "row3_one_901_times_nine_others_once_uuid_new_live",
			recorded:      appendAll(repeatN(bootUUID, 901), row3Singletons),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueCustomerRef,
			wantAction:    RepeatValueActionRefuse,
			wantDistinct:  10,
			wantRepeated:  1,
			wantTotal:     910,
		},
		{
			name:          "row3_one_901_times_nine_others_once_uuid_recorded_majority",
			recorded:      appendAll(repeatN(bootUUID, 901), row3Singletons),
			answerHasData: false,
			live:          bootUUID,
			wantKind:      RepeatValueCustomerRef,
			wantAction:    RepeatValueActionRecorded,
			wantDistinct:  10,
			wantRepeated:  1,
			wantTotal:     910,
		},
		{
			name:          "row3_one_901_times_nine_others_once_uuid_recorded_singleton",
			recorded:      appendAll(repeatN(bootUUID, 901), row3Singletons),
			answerHasData: false,
			live:          row3Singletons[4],
			wantKind:      RepeatValueCustomerRef,
			wantAction:    RepeatValueActionRecorded,
			wantDistinct:  10,
			wantRepeated:  1,
			wantTotal:     910,
		},

		// Canonical Row 4: 1 ID 10 times, 10 others once -> refuse never-recorded.
		{
			name:          "row4_one_10_times_ten_others_once_uuid_new_live",
			recorded:      appendAll(repeatN(bootUUID, 10), seqUUIDs("60000000-0006", 10)),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueCustomerRef,
			wantAction:    RepeatValueActionRefuse,
			wantDistinct:  11,
			wantRepeated:  1,
			wantTotal:     20,
		},
		{
			name:          "row4_one_10_times_ten_others_once_uuid_recorded_allowed",
			recorded:      appendAll(repeatN(bootUUID, 10), seqUUIDs("60000000-0006", 10)),
			answerHasData: false,
			live:          bootUUID,
			wantKind:      RepeatValueCustomerRef,
			wantAction:    RepeatValueActionRecorded,
			wantDistinct:  11,
			wantRepeated:  1,
			wantTotal:     20,
		},
		{
			name:          "row4_two_repeating_plus_one_singleton_still_refused",
			recorded:      appendAll(repeatN(bootUUID, 10), repeatN(bootUUID2, 10), []string{bootUUID3}),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueCustomerRef,
			wantAction:    RepeatValueActionRefuse,
			wantDistinct:  3,
			wantRepeated:  2,
			wantTotal:     21,
		},

		// Canonical Row 5: All different (every value occurs once) -> as before.
		{
			name:          "row5_all_different_20_uuids_new_live",
			recorded:      seqUUIDs("20000000-0002", 20),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueAllDistinct,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  20,
			wantRepeated:  0,
			wantTotal:     20,
		},
		{
			name:          "row5_all_different_902_uuids_new_live",
			recorded:      seqUUIDs("30000000-0003", 902),
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueAllDistinct,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  902,
			wantRepeated:  0,
			wantTotal:     902,
		},

		// Canonical Row 6: Only ONE distinct app-made UUID, occurring just ONCE -> confirm.
		{
			name:          "row6_single_distinct_value_once_uuid_new_live",
			recorded:      []string{bootUUID},
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionConfirmAppMade,
			wantDistinct:  1,
			wantRepeated:  0,
			wantTotal:     1,
		},
		{
			name:          "row6_single_distinct_value_once_uuid_recorded_live",
			recorded:      []string{bootUUID},
			answerHasData: false,
			live:          bootUUID,
			wantKind:      RepeatValueAppMadePerStart,
			wantAction:    RepeatValueActionRecorded,
			wantDistinct:  1,
			wantRepeated:  0,
			wantTotal:     1,
		},
		{
			name:          "row6_single_distinct_value_once_data_answer_as_before",
			recorded:      []string{bootUUID},
			answerHasData: true,
			live:          newUUID,
			wantKind:      RepeatValueAnswerHasData,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  1,
			wantRepeated:  0,
			wantTotal:     1,
		},

		// Format decides first: ordinary numbers and words are ALWAYS AsBefore,
		// however often they repeat (1, 2, 10, 20, or mixed).
		{
			name:          "format_ordinary_number_1_rec_as_before",
			recorded:      []string{custNum1},
			answerHasData: false,
			live:          newCustNum,
			wantKind:      RepeatValueNonAppFormat,
			wantAction:    RepeatValueActionAsBefore,
			wantTotal:     1,
			skipHashCheck: true,
		},
		{
			name:          "format_ordinary_number_2_recs_as_before",
			recorded:      repeatN(custNum1, 2),
			answerHasData: false,
			live:          newCustNum,
			wantKind:      RepeatValueNonAppFormat,
			wantAction:    RepeatValueActionAsBefore,
			wantTotal:     2,
			skipHashCheck: true,
		},
		{
			name:          "format_ordinary_number_10_recs_as_before",
			recorded:      repeatN(custNum1, 10),
			answerHasData: false,
			live:          newCustNum,
			wantKind:      RepeatValueNonAppFormat,
			wantAction:    RepeatValueActionAsBefore,
			wantTotal:     10,
			skipHashCheck: true,
		},
		{
			name:          "format_ordinary_number_two_repeating_as_before",
			recorded:      appendAll(repeatN(custNum1, 10), repeatN(custNum2, 10)),
			answerHasData: false,
			live:          newCustNum,
			wantKind:      RepeatValueNonAppFormat,
			wantAction:    RepeatValueActionAsBefore,
			wantTotal:     20,
			skipHashCheck: true,
		},
		{
			name:          "format_ordinary_word_status_repeating_as_before",
			recorded:      repeatN("active", 10),
			answerHasData: false,
			live:          "closed",
			wantKind:      RepeatValueNonAppFormat,
			wantAction:    RepeatValueActionAsBefore,
			wantTotal:     10,
			skipHashCheck: true,
		},
		{
			name:          "format_12hex_outside_lock_owner_field_as_before",
			field:         "host",
			recorded:      repeatN("a1b2c3d4e5f6", 10),
			answerHasData: false,
			live:          "9f8e7d6c5b4a",
			wantKind:      RepeatValueNonAppFormat,
			wantAction:    RepeatValueActionAsBefore,
			wantTotal:     10,
			skipHashCheck: true,
		},

		// Bare receipts only: an answer with data NEVER confirms via this rule
		// and returns AsBefore so existing read/data-answer matching runs unchanged.
		{
			name:          "data_answer_single_uuid_new_live_as_before",
			recorded:      repeatN(bootUUID, 20),
			answerHasData: true,
			live:          newUUID,
			wantKind:      RepeatValueAnswerHasData,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  1,
			wantRepeated:  1,
			wantTotal:     20,
		},
		{
			name:          "data_answer_two_repeating_uuids_new_live_as_before",
			recorded:      alternating(bootUUID, bootUUID2, 20),
			answerHasData: true,
			live:          newUUID,
			wantKind:      RepeatValueAnswerHasData,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  2,
			wantRepeated:  2,
			wantTotal:     20,
		},
		{
			name:          "data_answer_single_uuid_recorded_live_as_before",
			recorded:      repeatN(bootUUID, 20),
			answerHasData: true,
			live:          bootUUID,
			wantKind:      RepeatValueAnswerHasData,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  1,
			wantRepeated:  1,
			wantTotal:     20,
		},
		{
			name:          "data_answer_mixed_repeating_new_live_as_before",
			recorded:      appendAll(repeatN(bootUUID, 10), seqUUIDs("40000000-0004", 5)),
			answerHasData: true,
			live:          newUUID,
			wantKind:      RepeatValueAnswerHasData,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  6,
			wantRepeated:  1,
			wantTotal:     15,
		},
		{
			name:          "data_answer_all_distinct_new_live_as_before",
			recorded:      seqUUIDs("50000000-0005", 20),
			answerHasData: true,
			live:          newUUID,
			wantKind:      RepeatValueAnswerHasData,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  20,
			wantRepeated:  0,
			wantTotal:     20,
		},

		// Boundary case: empty recordings.
		{
			name:          "edge_empty_bare_receipt",
			recorded:      nil,
			answerHasData: false,
			live:          newUUID,
			wantKind:      RepeatValueUnclassified,
			wantAction:    RepeatValueActionAsBefore,
			wantDistinct:  0,
			wantRepeated:  0,
			wantTotal:     0,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Direct slice helpers.
			if got := ClassifyRepeatValuesForField(tc.field, tc.recorded, tc.answerHasData); got != tc.wantKind {
				t.Fatalf("ClassifyRepeatValuesForField() = %v, want %v", got, tc.wantKind)
			}
			if got := DecideRepeatValueForField(tc.field, tc.recorded, tc.live, tc.answerHasData); got != tc.wantAction {
				t.Fatalf("DecideRepeatValueForField() = %v, want %v", got, tc.wantAction)
			}

			// 2. Streaming string tracker.
			strTracker := NewRepeatValueTrackerForField(tc.field, 0)
			for _, v := range tc.recorded {
				strTracker.Observe(v)
			}
			if got := strTracker.Classify(tc.answerHasData); got != tc.wantKind {
				t.Fatalf("strTracker.Classify() = %v, want %v", got, tc.wantKind)
			}
			strSummary := strTracker.Summary(tc.answerHasData)
			if strSummary.Kind != tc.wantKind || strSummary.TotalRecordings != tc.wantTotal {
				t.Fatalf("strSummary = %+v, want kind=%v total=%d", strSummary, tc.wantKind, tc.wantTotal)
			}
			if got := strSummary.DecideLive(tc.live); got != tc.wantAction {
				t.Fatalf("strSummary.DecideLive(%q) = %v, want %v", tc.live, got, tc.wantAction)
			}

			if tc.skipHashCheck {
				return
			}

			// 3. Direct summary helper (for format-filtered values).
			if got := ClassifyRepeatValueSummary(tc.wantTotal, tc.wantDistinct, tc.wantRepeated, tc.answerHasData); got != tc.wantKind {
				t.Fatalf("ClassifyRepeatValueSummary(%d,%d,%d,%v) = %v, want %v",
					tc.wantTotal, tc.wantDistinct, tc.wantRepeated, tc.answerHasData, got, tc.wantKind)
			}
			if strSummary.DistinctValues != tc.wantDistinct || strSummary.RepeatedDistinct != tc.wantRepeated {
				t.Fatalf("strSummary counts = (%d,%d), want (%d,%d)",
					strSummary.DistinctValues, strSummary.RepeatedDistinct, tc.wantDistinct, tc.wantRepeated)
			}

			// 4. Streaming pre-hashed tracker (for format-filtered values).
			var hashTracker RepeatValueTracker
			for _, v := range tc.recorded {
				hashTracker.ObserveHash(testRepeatHash(v))
			}
			hashSummary := hashTracker.Summary(tc.answerHasData)
			if hashSummary.Kind != tc.wantKind {
				t.Fatalf("hashSummary.Kind = %v, want %v", hashSummary.Kind, tc.wantKind)
			}
			if got := hashSummary.DecideLiveHash(testRepeatHash(tc.live)); got != tc.wantAction {
				t.Fatalf("hashSummary.DecideLiveHash(%q) = %v, want %v", tc.live, got, tc.wantAction)
			}
		})
	}
}

func TestRepeatValue_ListFormAndMultiSlotWithRequestID(t *testing.T) {
	const (
		bootUUID  = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		fixedUUID = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		newUUID   = "c9bf9e57-1685-4c89-bafb-ff5af830be8a"
	)

	t.Run("list_single_value_902_recordings_confirmed", func(t *testing.T) {
		var tr RepeatValueTracker
		for i := 0; i < 902; i++ {
			tr.ObserveRecording(bootUUID)
		}
		sum := tr.Summary(false)
		if sum.Kind != RepeatValueAppMadePerStart || sum.DecideLive(newUUID) != RepeatValueActionConfirmAppMade {
			t.Fatalf("got kind=%v action=%v, want AppMadePerStart/ConfirmAppMade", sum.Kind, sum.DecideLive(newUUID))
		}
	})

	t.Run("list_duplicate_inside_same_recording_does_not_fake_cross_recording_repeat", func(t *testing.T) {
		var tr RepeatValueTracker
		for _, id := range seqUUIDs("70000000-0007", 20) {
			tr.ObserveRecording(id, id)
		}
		sum := tr.Summary(false)
		if sum.Kind != RepeatValueAllDistinct || sum.RepeatedDistinct != 0 || sum.DecideLive(newUUID) != RepeatValueActionAsBefore {
			t.Fatalf("got %+v action=%v, want AllDistinct/AsBefore", sum, sum.DecideLive(newUUID))
		}
	})

	t.Run("list_gt8_elements_deduped_per_recording", func(t *testing.T) {
		var tr RepeatValueTracker
		tenSame := repeatN(bootUUID, 10)
		for i := 0; i < 5; i++ {
			tr.ObserveRecording(tenSame...)
		}
		sum := tr.Summary(false)
		if sum.Kind != RepeatValueAppMadePerStart || sum.DistinctValues != 1 || sum.RepeatedDistinct != 1 {
			t.Fatalf("got %+v, want AppMadePerStart distinct=1 repeated=1", sum)
		}
		var htr RepeatValueTracker
		tenHashes := make([]uint64, 10)
		for i := range tenHashes {
			tenHashes[i] = testRepeatHash(bootUUID)
		}
		for i := 0; i < 5; i++ {
			htr.ObserveRecordingHashes(tenHashes...)
		}
		hsum := htr.Summary(false)
		if hsum.Kind != RepeatValueAppMadePerStart || hsum.DecideLiveHash(testRepeatHash(newUUID)) != RepeatValueActionConfirmAppMade {
			t.Fatalf("hash list got %+v, want AppMadePerStart/ConfirmAppMade", hsum)
		}
	})

	t.Run("list_mixed_repeating_customer_and_unique_refused", func(t *testing.T) {
		var tr RepeatValueTracker
		for _, id := range seqUUIDs("80000000-0008", 10) {
			tr.ObserveRecording(bootUUID, id)
		}
		sum := tr.Summary(false)
		if sum.Kind != RepeatValueCustomerRef || sum.DecideLive(newUUID) != RepeatValueActionRefuse {
			t.Fatalf("got %+v action=%v, want CustomerRef/Refuse", sum, sum.DecideLive(newUUID))
		}
		if sum.DecideLive(bootUUID) != RepeatValueActionRecorded {
			t.Fatalf("recorded list member should return Recorded, got %v", sum.DecideLive(bootUUID))
		}
	})

	t.Run("multi_slot_with_new_request_id_and_second_fixed_id", func(t *testing.T) {
		reqIDs := seqUUIDs("req-ids", 21)
		reqAct := DecideRepeatValue(reqIDs[:20], reqIDs[20], false)
		orderIDs := seqUUIDs("order-ids", 20)
		recOrderAct := DecideRepeatValue(orderIDs, orderIDs[5], false)
		bootAct := DecideRepeatValue(repeatN(bootUUID, 20), newUUID, false)
		twoPodAct := DecideRepeatValue(alternating(bootUUID, fixedUUID, 20), newUUID, false)
		fixed2Act := DecideRepeatValue(repeatN(fixedUUID, 20), "6ba7b810-9dad-41d1-80b4-00c04fd430c8", false)
		custAct := DecideRepeatValue(appendAll(repeatN(bootUUID, 15), seqUUIDs("cust-singletons", 5)), newUUID, false)
		newwAct := DecideRepeatValue(seqUUIDs("neww-ids", 20), newUUID, false)

		if got := CombineRepeatValueActions(bootAct, recOrderAct); got != RepeatValueActionConfirmAppMade {
			t.Fatalf("boot + recorded order_id = %v, want ConfirmAppMade", got)
		}
		if got := CombineRepeatValueActions(bootAct, fixed2Act); got != RepeatValueActionConfirmAppMade {
			t.Fatalf("boot + second fixed id = %v, want ConfirmAppMade", got)
		}
		if got := CombineRepeatValueActions(twoPodAct, recOrderAct); got != RepeatValueActionConfirmAppMade {
			t.Fatalf("two-pod + recorded order_id = %v, want ConfirmAppMade", got)
		}
		if got := CombineRepeatValueActions(bootAct, reqAct); got != RepeatValueActionAsBefore {
			t.Fatalf("boot + fresh request_id = %v, want AsBefore", got)
		}
		if got := CombineRepeatValueActions(twoPodAct, reqAct); got != RepeatValueActionAsBefore {
			t.Fatalf("two-pod + fresh request_id = %v, want AsBefore", got)
		}
		if got := CombineRepeatValueActions(bootAct, fixed2Act, reqAct); got != RepeatValueActionAsBefore {
			t.Fatalf("boot + second fixed id + fresh request_id = %v, want AsBefore", got)
		}
		if got := CombineRepeatValueActions(custAct, reqAct); got != RepeatValueActionRefuse {
			t.Fatalf("customer + fresh request_id = %v, want Refuse", got)
		}
		if got := CombineRepeatValueActions(bootAct, custAct); got != RepeatValueActionRefuse {
			t.Fatalf("fixed boot + refused customer = %v, want Refuse", got)
		}
		if got := CombineRepeatValueActions(newwAct, reqAct); got != RepeatValueActionAsBefore {
			t.Fatalf("all-distinct + fresh request_id = %v, want AsBefore", got)
		}
	})
}

func TestRepeatValueTracker_CapOverflowAndAllocsAndConcurrency(t *testing.T) {
	t.Run("cap_overflow_incomplete_set_never_refuses_recorded_past_cap_or_unknown", func(t *testing.T) {
		ids := seqUUIDs("aa000000-0001", 6)
		tr := NewRepeatValueTracker(4)
		htr := NewRepeatValueTracker(4)
		for _, v := range ids[:4] {
			tr.Observe(v)
			tr.Observe(v) // all 4 retained keys repeat
			htr.ObserveHash(testRepeatHash(v))
			htr.ObserveHash(testRepeatHash(v))
		}
		pastCap := ids[4]
		neverSeen := ids[5]
		tr.Observe(pastCap) // recorded past cap=4
		htr.ObserveHash(testRepeatHash(pastCap))
		sum := tr.Summary(false)
		hsum := htr.Summary(false)
		if sum.Kind != RepeatValueCustomerRef || hsum.Kind != RepeatValueCustomerRef {
			t.Fatalf("Kind = (%v,%v), want CustomerRef", sum.Kind, hsum.Kind)
		}
		if !sum.KnownSetIncomplete || !hsum.KnownSetIncomplete {
			t.Fatalf("expected KnownSetIncomplete=true after overflow")
		}
		if known, complete := sum.Known(ids[0]); !known || !complete {
			t.Fatalf("Known(ids[0]) = (%v,%v), want (true,true)", known, complete)
		}
		if sum.DecideLive(ids[0]) != RepeatValueActionRecorded || hsum.DecideLiveHash(testRepeatHash(ids[0])) != RepeatValueActionRecorded {
			t.Fatalf("retained recorded ids[0] must return Recorded")
		}
		// Recorded value past the cap: incomplete set must return AsBefore (never refuse).
		if known, complete := sum.Known(pastCap); known || complete {
			t.Fatalf("Known(pastCap) = (%v,%v), want (false,false)", known, complete)
		}
		if got := sum.DecideLive(pastCap); got != RepeatValueActionAsBefore {
			t.Fatalf("DecideLive(pastCap) = %v, want AsBefore", got)
		}
		if got := hsum.DecideLiveHash(testRepeatHash(pastCap)); got != RepeatValueActionAsBefore {
			t.Fatalf("DecideLiveHash(pastCap) = %v, want AsBefore", got)
		}
		// Unseen value when set is incomplete: also AsBefore (incomplete list never refuses).
		if known, complete := sum.Known(neverSeen); known || complete {
			t.Fatalf("Known(neverSeen) = (%v,%v), want (false,false)", known, complete)
		}
		if got := sum.DecideLive(neverSeen); got != RepeatValueActionAsBefore {
			t.Fatalf("DecideLive(neverSeen on incomplete set) = %v, want AsBefore", got)
		}
		if got := hsum.DecideLiveHash(testRepeatHash(neverSeen)); got != RepeatValueActionAsBefore {
			t.Fatalf("DecideLiveHash(neverSeen on incomplete set) = %v, want AsBefore", got)
		}
		// Caller with authoritative external index can supply liveInRecorded explicitly.
		if sum.DecideLiveKnown(true) != RepeatValueActionRecorded {
			t.Fatalf("DecideLiveKnown(true) = %v, want Recorded", sum.DecideLiveKnown(true))
		}
		if sum.DecideLiveKnown(false) != RepeatValueActionRefuse {
			t.Fatalf("DecideLiveKnown(false) = %v, want Refuse", sum.DecideLiveKnown(false))
		}
	})

	t.Run("cap_overflow_all_distinct_stays_all_distinct", func(t *testing.T) {
		tr := NewRepeatValueTracker(4)
		for _, v := range seqUUIDs("bb-all-distinct", 10) {
			tr.Observe(v)
		}
		sum := tr.Summary(false)
		if sum.Kind != RepeatValueAllDistinct || !sum.KnownSetIncomplete {
			t.Fatalf("got %+v, want AllDistinct + KnownSetIncomplete", sum)
		}
		if sum.DecideLive("c9bf9e57-1685-4c89-bafb-ff5af830be8a") != RepeatValueActionAsBefore {
			t.Fatalf("DecideLive = %v, want AsBefore", sum.DecideLive("c9bf9e57-1685-4c89-bafb-ff5af830be8a"))
		}
	})

	t.Run("zero_alloc_single_value_streaming_path", func(t *testing.T) {
		if raceDetectorEnabled {
			t.Skip("alloc count not deterministic under -race")
		}
		allocs := testing.AllocsPerRun(100, func() {
			var tr RepeatValueTracker
			for i := 0; i < 64; i++ {
				tr.Observe("f47ac10b-58cc-4372-a567-0e02b2c3d479")
			}
			sum := tr.Summary(false)
			if sum.DecideLive("c9bf9e57-1685-4c89-bafb-ff5af830be8a") != RepeatValueActionConfirmAppMade {
				t.Fatalf("unexpected verdict")
			}
		})
		if allocs != 0 {
			t.Fatalf("single-value streaming path allocated %.1f times, want 0", allocs)
		}
	})

	t.Run("summary_snapshot_safe_under_concurrent_reads_and_tracker_writes", func(t *testing.T) {
		ids := seqUUIDs("cc000000-0003", 105)
		tr := NewRepeatValueTracker(64)
		tr.Observe(ids[0])
		tr.Observe(ids[0])
		tr.Observe(ids[1])
		sum := tr.Summary(false)

		var wg sync.WaitGroup
		wg.Add(5)
		go func() {
			defer wg.Done()
			for _, v := range ids[2:102] {
				tr.Observe(v)
			}
		}()
		for g := 0; g < 4; g++ {
			go func() {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					if sum.DecideLive(ids[0]) != RepeatValueActionRecorded {
						t.Errorf("recorded id refused")
						return
					}
					if sum.DecideLive(ids[104]) != RepeatValueActionRefuse {
						t.Errorf("unknown id not refused")
						return
					}
				}
			}()
		}
		wg.Wait()
	})
}

func TestRepeatValue_AnswerHasDataAndCombineRules(t *testing.T) {
	const (
		podUUID    = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		newPodUUID = "c9bf9e57-1685-4c89-bafb-ff5af830be8a"
	)

	t.Run("a_read_with_data_single_recorded_value_new_live_is_as_before", func(t *testing.T) {
		rec := repeatN(podUUID, 20)
		if got := DecideRepeatValue(rec, newPodUUID, true); got != RepeatValueActionAsBefore {
			t.Fatalf("DecideRepeatValue(data, new) = %v, want AsBefore", got)
		}
		if got := DecideRepeatValueFromKind(RepeatValueAnswerHasData, false); got != RepeatValueActionAsBefore {
			t.Fatalf("DecideRepeatValueFromKind(AnswerHasData, false) = %v, want AsBefore", got)
		}
		var tr RepeatValueTracker
		for _, v := range rec {
			tr.Observe(v)
		}
		if got := tr.Summary(true).DecideLive(newPodUUID); got != RepeatValueActionAsBefore {
			t.Fatalf("Summary(true).DecideLive(new) = %v, want AsBefore", got)
		}
	})

	t.Run("b1_pod_id_plus_new_order_id_stays_as_before", func(t *testing.T) {
		orders := seqUUIDs("b1-orders", 21)
		podAct := DecideRepeatValue(repeatN(podUUID, 20), newPodUUID, false)
		orderAct := DecideRepeatValue(orders[:20], orders[20], false)
		if got := CombineRepeatValueActions(podAct, orderAct); got != RepeatValueActionAsBefore {
			t.Fatalf("Combine(new pod_id, new order_id) = %v, want AsBefore", got)
		}
	})

	t.Run("b2_pod_id_plus_recorded_order_id_confirms", func(t *testing.T) {
		orders := seqUUIDs("ee000000-0005", 20)
		podAct := DecideRepeatValue(repeatN(podUUID, 20), newPodUUID, false)
		orderAct := DecideRepeatValue(orders, orders[5], false)
		if got := CombineRepeatValueActions(podAct, orderAct); got != RepeatValueActionConfirmAppMade {
			t.Fatalf("Combine(new pod_id, recorded order_id) = %v, want ConfirmAppMade", got)
		}
		var podTr, ordTr RepeatValueTracker
		for _, v := range repeatN(podUUID, 20) {
			podTr.Observe(v)
		}
		for _, v := range orders {
			ordTr.Observe(v)
		}
		if got := CombineRepeatValueActions(podTr.Summary(false).DecideLive(newPodUUID), ordTr.Summary(false).DecideLive(orders[5])); got != RepeatValueActionConfirmAppMade {
			t.Fatalf("streaming Combine(new pod_id, recorded order_id) = %v, want ConfirmAppMade", got)
		}
	})

	t.Run("b3_pod_id_plus_timestamp_and_request_id_in_heartbeat_is_as_before", func(t *testing.T) {
		reqs := seqUUIDs("b3-reqs", 21)
		podAct := DecideRepeatValue(repeatN(podUUID, 20), newPodUUID, false)
		tsAct := DecideRepeatValue(seqNumbers(1700000000, 20), "1700009999", false)
		reqAct := DecideRepeatValue(reqs[:20], reqs[20], false)
		if got := CombineRepeatValueActions(podAct, tsAct, reqAct); got != RepeatValueActionAsBefore {
			t.Fatalf("Combine(new pod_id, new ts, new request_id) = %v, want AsBefore", got)
		}
	})

	t.Run("f2_container_id_on_lock_owner_plus_timestamp_keeps_confirmed_slot_satisfied", func(t *testing.T) {
		const (
			recOwner  = "a1b2c3d4e5f6"
			liveOwner = "9f8e7d6c5b4a"
		)
		recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
		liveAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		recTS := make([]string, 20)
		for i := range recTS {
			recTS[i] = recAt.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		}
		liveTS := liveAt.Format(time.RFC3339)

		ownerAct := DecideRepeatValueForField("locked_by", repeatN(recOwner, 20), liveOwner, false)
		tsAct := DecideRepeatValueForField("seen_at", recTS, liveTS, false)
		if ownerAct != RepeatValueActionConfirmAppMade {
			t.Fatalf("lock-owner container slot = %v, want ConfirmAppMade", ownerAct)
		}
		if tsAct != RepeatValueActionAsBefore {
			t.Fatalf("timestamp slot = %v, want AsBefore", tsAct)
		}
		if got := CombineRepeatValueActions(ownerAct, tsAct); got != RepeatValueActionAsBefore {
			t.Fatalf("Combine(container_id, timestamp) = %v, want AsBefore", got)
		}
		// Caller contract on combined AsBefore: keep ConfirmAppMade slot satisfied
		// and run the existing bare-receipt admit rule only on the remaining AsBefore slot.
		if !AdmitBareReceiptWriteDiffWithOptions("seen_at", recTS[0], liveTS, Options{RecordedAt: recAt, Now: liveAt}) {
			t.Fatalf("remaining AsBefore timestamp slot must be admitted by existing bare-receipt rule")
		}
	})

	t.Run("f3_business_order_customer_and_amount_1_2_10_recs_always_as_before", func(t *testing.T) {
		for _, n := range []int{1, 2, 10} {
			t.Run(fmt.Sprintf("recs_%d", n), func(t *testing.T) {
				custAct := DecideRepeatValueForField("customer", repeatN("1001", n), "2002", false)
				amtAct := DecideRepeatValueForField("amount", repeatN("50", n), "70", false)
				if custAct != RepeatValueActionAsBefore {
					t.Fatalf("customer (n=%d) = %v, want AsBefore", n, custAct)
				}
				if amtAct != RepeatValueActionAsBefore {
					t.Fatalf("amount (n=%d) = %v, want AsBefore", n, amtAct)
				}
				if got := CombineRepeatValueActions(custAct, amtAct); got != RepeatValueActionAsBefore {
					t.Fatalf("Combine(customer, amount, n=%d) = %v, want AsBefore", n, got)
				}
				// Same business order with a UUID pod ID beside it MUST stay AsBefore.
				podAct := DecideRepeatValueForField("pod_id", repeatN(podUUID, n), newPodUUID, false)
				if podAct != RepeatValueActionConfirmAppMade {
					t.Fatalf("pod_id (n=%d) = %v, want ConfirmAppMade", n, podAct)
				}
				if got := CombineRepeatValueActions(podAct, custAct, amtAct); got != RepeatValueActionAsBefore {
					t.Fatalf("Combine(pod_id, customer, amount, n=%d) = %v, want AsBefore", n, got)
				}
			})
		}
	})

	t.Run("f3_single_recording_startup_uuid_confirms", func(t *testing.T) {
		if got := DecideRepeatValue([]string{podUUID}, newPodUUID, false); got != RepeatValueActionConfirmAppMade {
			t.Fatalf("single-recording startup UUID = %v, want ConfirmAppMade", got)
		}
	})
}
