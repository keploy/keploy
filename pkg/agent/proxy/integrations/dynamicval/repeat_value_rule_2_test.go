package dynamicval

import (
	"fmt"
	"testing"
)

func TestRepeatValueTracker_ByteIdenticalRequestsCountedOnce(t *testing.T) {
	const pollReqID = "54c576ec-2eba-40b9-aa9b-deb6b33f1bab"
	const pollCust = "9a452baa-9c13-4a87-a691-34291aeb2bf0"

	t.Run("5000_identical_polls_plus_300_unique_requests_all_distinct", func(t *testing.T) {
		tr := NewRepeatValueTracker(0)
		pollHi, pollLo := RepeatRequestHash([]byte("POLL|" + pollCust + "|" + pollReqID))
		for i := 0; i < 5000; i++ {
			tr.ObserveWithRequestHash(pollReqID, pollHi, pollLo)
		}
		for i := 0; i < 300; i++ {
			custUUID := fmt.Sprintf("ced3789a-a51f-4fb8-a3c9-%012x", i+1)
			reqUUID := fmt.Sprintf("2ae1be88-6877-4859-adce-%012x", i+1)
			hi, lo := RepeatRequestHash([]byte("CUST|" + custUUID + "|" + reqUUID))
			tr.ObserveWithRequestHash(reqUUID, hi, lo)
		}

		sum := tr.Summary(false)
		if sum.Kind != RepeatValueAllDistinct {
			t.Fatalf("5,000 identical polls + 300 unique requests: got kind=%s (total=%d distinct=%d repeated=%d), want all_distinct",
				sum.Kind, sum.TotalRecordings, sum.DistinctValues, sum.RepeatedDistinct)
		}
		if sum.TotalRecordings != 301 || sum.DistinctValues != 301 || sum.RepeatedDistinct != 0 {
			t.Fatalf("unexpected counts: total=%d distinct=%d repeated=%d, want 301/301/0",
				sum.TotalRecordings, sum.DistinctValues, sum.RepeatedDistinct)
		}
		if act := sum.DecideLive("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"); act != RepeatValueActionAsBefore {
			t.Fatalf("fresh live request_id must NOT be refused, got %s", act)
		}
	})

	t.Run("customer_repeating_across_distinct_requests_still_refused", func(t *testing.T) {
		tr := NewRepeatValueTracker(0)
		pollHi, pollLo := RepeatRequestHash([]byte("POLL|" + pollCust + "|" + pollReqID))
		for i := 0; i < 5000; i++ {
			tr.ObserveWithRequestHash(pollCust, pollHi, pollLo)
		}
		for i := 0; i < 300; i++ {
			custUUID := fmt.Sprintf("ced3789a-a51f-4fb8-a3c9-%012x", i+1)
			reqUUID := fmt.Sprintf("2ae1be88-6877-4859-adce-%012x", i+1)
			hi, lo := RepeatRequestHash([]byte("CUST|" + custUUID + "|" + reqUUID))
			tr.ObserveWithRequestHash(custUUID, hi, lo)
		}
		// Customer 0 makes a second distinct request with a different request_id.
		hi2, lo2 := RepeatRequestHash([]byte("CUST|ced3789a-a51f-4fb8-a3c9-000000000001|3bf2cf99-7988-496a-beef-000000000999"))
		tr.ObserveWithRequestHash("ced3789a-a51f-4fb8-a3c9-000000000001", hi2, lo2)

		sum := tr.Summary(false)
		if sum.Kind != RepeatValueCustomerRef {
			t.Fatalf("customer repeating across distinct requests: got kind=%s, want customer_ref", sum.Kind)
		}
		if act := sum.DecideLive("f9e8d7c6-b5a4-4938-8726-1504f3e2d1c0"); act != RepeatValueActionRefuse {
			t.Fatalf("never-recorded customer must be refused, got %s", act)
		}
	})

	t.Run("hash_and_recording_variants_plus_cap_overflow_safe", func(t *testing.T) {
		trH := NewRepeatValueTracker(0)
		pollHi, pollLo := RepeatRequestHash([]byte("POLL"))
		for i := 0; i < 100; i++ {
			trH.ObserveHashWithRequestHash(101, pollHi, pollLo)
		}
		for i := 0; i < 5; i++ {
			hi, lo := RepeatRequestHash([]byte(fmt.Sprintf("REQ-%d", i)))
			trH.ObserveHashWithRequestHash(uint64(200+i), hi, lo)
		}
		if got := trH.Classify(false); got != RepeatValueAllDistinct {
			t.Fatalf("ObserveHashWithRequestHash: got %s, want all_distinct", got)
		}

		trRec := NewRepeatValueTracker(0)
		u1 := "1a2b3c4d-5e6f-4789-8abc-def012345678"
		u2 := "2b3c4d5e-6f7a-489b-9bcd-ef0123456789"
		u3 := "3c4d5e6f-7a8b-49ac-acde-f0123456789a"
		hiA, loA := RepeatRequestHash([]byte("REC-A"))
		hiB, loB := RepeatRequestHash([]byte("REC-B"))
		trRec.ObserveRecordingWithRequestHash(hiA, loA, u1, u2)
		trRec.ObserveRecordingWithRequestHash(hiA, loA, u1, u2)
		trRec.ObserveRecordingWithRequestHash(hiB, loB, u3)
		if sum := trRec.Summary(false); sum.Kind != RepeatValueAllDistinct || sum.TotalRecordings != 2 || sum.DistinctValues != 3 {
			t.Fatalf("ObserveRecordingWithRequestHash: got %+v, want all_distinct total=2 distinct=3", sum)
		}

		trRecH := NewRepeatValueTracker(0)
		trRecH.ObserveRecordingHashesWithRequestHash(hiA, loA, 11, 22)
		trRecH.ObserveRecordingHashesWithRequestHash(hiA, loA, 11, 22)
		trRecH.ObserveRecordingHashesWithRequestHash(hiB, loB, 33)
		if sum := trRecH.Summary(false); sum.Kind != RepeatValueAllDistinct || sum.TotalRecordings != 2 {
			t.Fatalf("ObserveRecordingHashesWithRequestHash: got %+v, want all_distinct total=2", sum)
		}

		// Capped tracker overflow on request hashes sets KnownSetIncomplete -> never refuses.
		trCap := NewRepeatValueTracker(2)
		for i := 0; i < 4; i++ {
			hi, lo := RepeatRequestHash([]byte(fmt.Sprintf("CAP-%d", i)))
			val := u1
			if i == 3 {
				val = u2
			}
			trCap.ObserveWithRequestHash(val, hi, lo)
		}
		sumCap := trCap.Summary(false)
		if !sumCap.KnownSetIncomplete {
			t.Fatalf("capped tracker must mark KnownSetIncomplete=true")
		}
		if act := sumCap.DecideLive(u3); act != RepeatValueActionAsBefore {
			t.Fatalf("capped tracker must never refuse, got %s", act)
		}
	})
}
