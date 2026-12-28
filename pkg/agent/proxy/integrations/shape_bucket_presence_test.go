package integrations

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func buildPresenceTestIndex(t *testing.T, isWrite bool, maxBytes int64, recs []ShapeBucketExtracted, pauseTimes []time.Time, sched *models.WindowSchedule) *ShapeBucketIndex {
	t.Helper()
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	db := newStagingBucketTestDB()
	if sched != nil {
		db.sched = sched
	}
	mocks := make([]*models.Mock, len(recs))
	byName := make(map[string]ShapeBucketExtracted, len(recs))
	for i, ext := range recs {
		name := fmt.Sprintf("rec-%05d", i)
		ts := base.Add(time.Duration(i) * time.Second)
		if i < len(pauseTimes) && !pauseTimes[i].IsZero() {
			ts = pauseTimes[i]
		}
		mocks[i] = &models.Mock{
			Name: name,
			Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
			},
		}
		byName[name] = ext
	}
	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:    models.MySQL,
		SubKind: 42,
		IsWrite: isWrite,
		Shape:   fmt.Sprintf("presence-test-w=%v-mb=%d-n=%d", isWrite, maxBytes, len(recs)),
		Limits:  ShapeScanLimits{MaxBytes: maxBytes},
		Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return byName[m.Name]
		},
	})
	if err != nil {
		t.Fatalf("GetOrBuildShapeBucketIndex failed: %v", err)
	}
	return idx
}

func TestProbeSlotValuePresence_WriteUnclearWeekdayAndWrappedUUID(t *testing.T) {
	u1 := "550e8400-e29b-41d4-a716-446655440001"
	u2 := "550e8400-e29b-41d4-a716-446655440002"
	uNew := "550e8400-e29b-41d4-a716-446655449999"

	recs := []ShapeBucketExtracted{
		{
			AnswerHasData: false,
			LoginHash:     11,
			Slots: []ShapeBucketSlot{
				{FieldName: "hex_id", Value: "a1b2c3d4e5f6", Class: ShapeBucketSlotPlain},
				{FieldName: "order_ref", Value: "order-1001", Class: ShapeBucketSlotPlain},
				{FieldName: "client_ip", Value: "10.0.1.1", Class: ShapeBucketSlotPlain},
				{FieldName: "day_of_week", Value: "5", Class: ShapeBucketSlotPlain},
				{FieldName: "weekday", Value: "Friday", Class: ShapeBucketSlotPlain, CaseInsensitive: true},
				{FieldName: "session_id", Value: "sess:" + u1, Class: ShapeBucketSlotPlain},
				{FieldName: "req_uuid", Value: u1, Class: ShapeBucketSlotPlain},
				{FieldName: "amount", Value: "100", Class: ShapeBucketSlotPlain},
				{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
				{FieldName: "hour", Value: "14", Class: ShapeBucketSlotPlain},
			},
		},
		{
			AnswerHasData: false,
			LoginHash:     22,
			Slots: []ShapeBucketSlot{
				{FieldName: "hex_id", Value: "123456789e42", Class: ShapeBucketSlotPlain},
				{FieldName: "order_ref", Value: "order-1002", Class: ShapeBucketSlotPlain},
				{FieldName: "client_ip", Value: "10.0.1.2", Class: ShapeBucketSlotPlain},
				{FieldName: "day_of_week", Value: "6", Class: ShapeBucketSlotPlain},
				{FieldName: "weekday", Value: "Saturday", Class: ShapeBucketSlotPlain, CaseInsensitive: true},
				{FieldName: "session_id", Value: "sess:" + u2, Class: ShapeBucketSlotPlain},
				{FieldName: "req_uuid", Value: u2, Class: ShapeBucketSlotPlain},
				{FieldName: "amount", Value: "200", Class: ShapeBucketSlotPlain},
				{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
				{FieldName: "hour", Value: "15", Class: ShapeBucketSlotPlain},
			},
		},
	}

	writeIdx := buildPresenceTestIndex(t, true, 0, recs, nil, nil)
	if !writeIdx.Complete || !writeIdx.IsWrite {
		t.Fatalf("expected Complete write index, got Complete=%v IsWrite=%v", writeIdx.Complete, writeIdx.IsWrite)
	}
	if !writeIdx.PosExactOnly(9) || !writeIdx.PosUnsafe(9) {
		t.Fatalf("expected hour slot 9 to be PosExactOnly=true and PosUnsafe=true, got exactOnly=%v unsafe=%v",
			writeIdx.PosExactOnly(9), writeIdx.PosUnsafe(9))
	}
	if !writeIdx.PosUnsafe(3) {
		t.Fatalf("expected day_of_week slot 3 to remain PosUnsafe=true")
	}

	// Query on default RefuseUnclearOff MUST remain unaffected by posExactOnly:
	// a new weekday + hour + 12-hex + sess:<uuid> on same day must NOT return NeverRecorded.
	liveNew := []ShapeBucketSlot{
		{FieldName: "hex_id", Value: "deadbeef1234", Class: ShapeBucketSlotPlain},
		{FieldName: "order_ref", Value: "order-1500001", Class: ShapeBucketSlotPlain},
		{FieldName: "client_ip", Value: "10.9.9.9", Class: ShapeBucketSlotPlain},
		{FieldName: "day_of_week", Value: "1", Class: ShapeBucketSlotPlain},
		{FieldName: "weekday", Value: "Monday", Class: ShapeBucketSlotPlain, CaseInsensitive: true},
		{FieldName: "session_id", Value: "sess:" + uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "req_uuid", Value: uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "amount", Value: "100.0", Class: ShapeBucketSlotPlain}, // matches "100"
		{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		{FieldName: "hour", Value: "22", Class: ShapeBucketSlotPlain},
	}
	qDefault := writeIdx.Query(liveNew, ShapeBucketQueryOpts{
		Now:           time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
		RefuseUnclear: ShapeBucketRefuseUnclearOff,
	})
	if qDefault.NeverRecorded {
		t.Fatalf("Query(RefuseUnclearOff) must never refuse via posExactOnly: %+v", qDefault)
	}
	// Even RefuseUnclearAlways MUST NOT refuse on posExactOnly runtime fields (hour).
	liveOnlyNewHour := []ShapeBucketSlot{
		{FieldName: "hex_id", Value: "a1b2c3d4e5f6", Class: ShapeBucketSlotPlain},
		{FieldName: "order_ref", Value: "order-1001", Class: ShapeBucketSlotPlain},
		{FieldName: "client_ip", Value: "10.0.1.1", Class: ShapeBucketSlotPlain},
		{FieldName: "day_of_week", Value: "5", Class: ShapeBucketSlotPlain},
		{FieldName: "weekday", Value: "Friday", Class: ShapeBucketSlotPlain, CaseInsensitive: true},
		{FieldName: "session_id", Value: "sess:" + u1, Class: ShapeBucketSlotPlain},
		{FieldName: "req_uuid", Value: u1, Class: ShapeBucketSlotPlain},
		{FieldName: "amount", Value: "100", Class: ShapeBucketSlotPlain},
		{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		{FieldName: "hour", Value: "22", Class: ShapeBucketSlotPlain},
	}
	if qHour := writeIdx.Query(liveOnlyNewHour, ShapeBucketQueryOpts{
		Now:           time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
		RefuseUnclear: ShapeBucketRefuseUnclearAlways,
	}); qHour.NeverRecorded {
		t.Fatalf("Query(RefuseUnclearAlways) must never refuse on posExactOnly slot (hour): %+v", qHour)
	}

	// ProbeSlotValuePresence reports exact Absent/Present/Unknown per slot.
	presNew := writeIdx.ProbeSlotValuePresence(liveNew, ShapeBucketQueryOpts{LoginHash: 22})
	if !presNew.Usable || !presNew.HasRepresentative || presNew.RepresentativeRecIdx != 1 {
		t.Fatalf("unexpected probe metadata: %+v", presNew)
	}
	wantNew := []ShapeBucketSlotPresenceState{
		ShapeBucketSlotPresenceAbsent,  // 12-hex
		ShapeBucketSlotPresenceAbsent,  // order-N
		ShapeBucketSlotPresenceAbsent,  // IP
		ShapeBucketSlotPresenceAbsent,  // day_of_week=1
		ShapeBucketSlotPresenceAbsent,  // weekday=Monday
		ShapeBucketSlotPresenceAbsent,  // sess:<new-uuid>
		ShapeBucketSlotPresenceAbsent,  // bare <new-uuid>
		ShapeBucketSlotPresencePresent, // amount 100.0 == 100
		ShapeBucketSlotPresenceUnknown, // date slot
		ShapeBucketSlotPresenceAbsent,  // hour=22 (posExactOnly)
	}
	for i, want := range wantNew {
		if presNew.States[i] != want {
			t.Errorf("liveNew slot %d (%s): got %v, want %v", i, liveNew[i].FieldName, presNew.States[i], want)
		}
	}

	// Recorded values all report Present (including dashless uppercase UUID, 12-hex with 'e', and case-folded weekday).
	liveRec := []ShapeBucketSlot{
		{FieldName: "hex_id", Value: "123456789e42", Class: ShapeBucketSlotPlain},
		{FieldName: "order_ref", Value: "order-1002", Class: ShapeBucketSlotPlain},
		{FieldName: "client_ip", Value: "10.0.1.1", Class: ShapeBucketSlotPlain},
		{FieldName: "day_of_week", Value: "5", Class: ShapeBucketSlotPlain},
		{FieldName: "weekday", Value: "FRIDAY", Class: ShapeBucketSlotPlain, CaseInsensitive: true},
		{FieldName: "session_id", Value: "sess:" + u1, Class: ShapeBucketSlotPlain},
		{FieldName: "req_uuid", Value: "550E8400E29B41D4A716446655440002", Class: ShapeBucketSlotPlain},
		{FieldName: "amount", Value: "200", Class: ShapeBucketSlotPlain},
		{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		{FieldName: "hour", Value: "14", Class: ShapeBucketSlotPlain},
	}
	presRec := writeIdx.ProbeSlotValuePresence(liveRec, ShapeBucketQueryOpts{})
	if !presRec.Usable {
		t.Fatalf("expected Usable=true for recorded probe")
	}
	for i := 0; i < 10; i++ {
		want := ShapeBucketSlotPresencePresent
		if i == 8 {
			want = ShapeBucketSlotPresenceUnknown
		}
		if presRec.States[i] != want {
			t.Errorf("liveRec slot %d (%s): got %v, want %v", i, liveRec[i].FieldName, presRec.States[i], want)
		}
	}

	// Read index MUST stay completely untouched: PosExactOnly=false, ProbeSlotValuePresence Usable=false / all Unknown.
	readIdx := buildPresenceTestIndex(t, false, 0, recs, nil, nil)
	if readIdx.IsWrite {
		t.Fatalf("expected read index IsWrite=false")
	}
	for p := 0; p < readIdx.NumSlots; p++ {
		if readIdx.PosExactOnly(p) {
			t.Fatalf("read index slot %d must never set PosExactOnly", p)
		}
	}
	presRead := readIdx.ProbeSlotValuePresence(liveNew, ShapeBucketQueryOpts{})
	if presRead.Usable {
		t.Fatalf("ProbeSlotValuePresence on read index must return Usable=false by default, got %+v", presRead)
	}
	for i, st := range presRead.States {
		if st != ShapeBucketSlotPresenceUnknown {
			t.Errorf("read index slot %d: got %v, want Unknown", i, st)
		}
	}
	// Explicit AllowReadPresence opt-in (for parsers that already refuse such
	// reads) probes existing read hashes without touching PosExactOnly (hour stays Unknown).
	presReadOpt := readIdx.ProbeSlotValuePresence(liveNew, ShapeBucketQueryOpts{AllowReadPresence: true})
	if !presReadOpt.Usable {
		t.Fatalf("ProbeSlotValuePresence(AllowReadPresence: true) expected Usable=true")
	}
	if presReadOpt.States[0] != ShapeBucketSlotPresenceAbsent ||
		presReadOpt.States[1] != ShapeBucketSlotPresenceAbsent ||
		presReadOpt.States[5] != ShapeBucketSlotPresenceAbsent ||
		presReadOpt.States[7] != ShapeBucketSlotPresencePresent ||
		presReadOpt.States[9] != ShapeBucketSlotPresenceUnknown {
		t.Fatalf("unexpected AllowReadPresence states: %+v", presReadOpt.States)
	}
}

func TestProbeSlotValuePresence_UnknownForUnsafeMixedDroppedAndIncomplete(t *testing.T) {
	u1 := "550e8400-e29b-41d4-a716-446655440010"
	u2 := "550e8400-e29b-41d4-a716-446655440020"

	recs := []ShapeBucketExtracted{
		{
			Slots: []ShapeBucketSlot{
				{FieldName: "payload", Value: `{"a":1}`, Class: ShapeBucketSlotUnsafe},            // 0: explicit unsafe
				{FieldName: "trace_id", Value: "a1b2c3d4e5f6", Class: ShapeBucketSlotPlain},       // 1: unsafe field name
				{FieldName: "x-request-id", Value: u1, Class: ShapeBucketSlotPlain},               // 2: correlation header + UUID
				{FieldName: "redacted_col", Value: "<redacted>", Class: ShapeBucketSlotPlain},     // 3: redacted sentinel
				{FieldName: "mixed_case", Value: "Alpha", Class: ShapeBucketSlotPlain},            // 4: mixed case sensitivity
				{FieldName: "mixed_uuid_first", Value: "sess:" + u1, Class: ShapeBucketSlotPlain}, // 5: UUID then non-UUID
				{FieldName: "mixed_word_first", Value: "alice", Class: ShapeBucketSlotPlain},      // 6: non-UUID then UUID
				{FieldName: "case_sens_col", Value: "ExactVal", Class: ShapeBucketSlotPlain},      // 7: case-sensitive cohort
				{FieldName: "clean_order", Value: "order-1001", Class: ShapeBucketSlotPlain},      // 8: clean unclear slot
				{FieldName: "trace_id", Value: u1, Class: ShapeBucketSlotPlain},                   // 9: unsafe field + bare UUID
				{FieldName: "nonce", Value: u1, Class: ShapeBucketSlotPlain},                      // 10: unsafe field + bare UUID
				{FieldName: "request_id", Value: "sess:" + u1, Class: ShapeBucketSlotPlain},       // 11: unsafe field + wrapped UUID
				{FieldName: "span_id", Value: u1, Class: ShapeBucketSlotPlain},                    // 12: unsafe field + bare UUID
				{FieldName: "token", Value: u1, Class: ShapeBucketSlotPlain},                      // 13: unsafe field + bare UUID
				{FieldName: "idempotency_key", Value: u1, Class: ShapeBucketSlotPlain},            // 14: unsafe field + bare UUID
				{FieldName: "authorization", Value: u1, Class: ShapeBucketSlotPlain},              // 15: credential field + bare UUID
				{FieldName: "session_id", Value: u1, Class: ShapeBucketSlotPlain},                 // 16: session_id + BARE UUID (must stay Unknown)
			},
		},
		{
			Slots: []ShapeBucketSlot{
				{FieldName: "payload", Value: `{"a":2}`, Class: ShapeBucketSlotUnsafe},
				{FieldName: "trace_id", Value: "001122334455", Class: ShapeBucketSlotPlain},
				{FieldName: "x-request-id", Value: u2, Class: ShapeBucketSlotPlain},
				{FieldName: "redacted_col", Value: "plain", Class: ShapeBucketSlotPlain},
				{FieldName: "mixed_case", Value: "beta", Class: ShapeBucketSlotPlain, CaseInsensitive: true},
				{FieldName: "mixed_uuid_first", Value: "bob", Class: ShapeBucketSlotPlain},
				{FieldName: "mixed_word_first", Value: "sess:" + u2, Class: ShapeBucketSlotPlain},
				{FieldName: "case_sens_col", Value: "ExactVal2", Class: ShapeBucketSlotPlain},
				{FieldName: "clean_order", Value: "order-1002", Class: ShapeBucketSlotPlain},
				{FieldName: "trace_id", Value: u2, Class: ShapeBucketSlotPlain},
				{FieldName: "nonce", Value: u2, Class: ShapeBucketSlotPlain},
				{FieldName: "request_id", Value: "sess:" + u2, Class: ShapeBucketSlotPlain},
				{FieldName: "span_id", Value: u2, Class: ShapeBucketSlotPlain},
				{FieldName: "token", Value: u2, Class: ShapeBucketSlotPlain},
				{FieldName: "idempotency_key", Value: u2, Class: ShapeBucketSlotPlain},
				{FieldName: "authorization", Value: u2, Class: ShapeBucketSlotPlain},
				{FieldName: "session_id", Value: u2, Class: ShapeBucketSlotPlain},
			},
		},
	}

	idx := buildPresenceTestIndex(t, true, 0, recs, nil, nil)
	uNew := "550e8400-e29b-41d4-a716-446655440099"
	live := []ShapeBucketSlot{
		{FieldName: "payload", Value: `{"a":9}`, Class: ShapeBucketSlotUnsafe},
		{FieldName: "trace_id", Value: "deadbeef1234", Class: ShapeBucketSlotPlain},
		{FieldName: "x-request-id", Value: uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "redacted_col", Value: "other", Class: ShapeBucketSlotPlain},
		{FieldName: "mixed_case", Value: "gamma", Class: ShapeBucketSlotPlain},
		{FieldName: "mixed_uuid_first", Value: "charlie", Class: ShapeBucketSlotPlain},
		{FieldName: "mixed_word_first", Value: "charlie", Class: ShapeBucketSlotPlain},
		{FieldName: "case_sens_col", Value: "exactval", Class: ShapeBucketSlotPlain, CaseInsensitive: true}, // live asks CI on CS cohort
		{FieldName: "clean_order", Value: "order-9999", Class: ShapeBucketSlotPlain},
		{FieldName: "", Value: uNew, Class: ShapeBucketSlotPlain}, // even empty live field stays Unknown when recorded was trace_id
		{FieldName: "nonce", Value: uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "request_id", Value: "sess:" + uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "span_id", Value: uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "token", Value: uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "idempotency_key", Value: uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "authorization", Value: uNew, Class: ShapeBucketSlotPlain},
		{FieldName: "session_id", Value: uNew, Class: ShapeBucketSlotPlain},
	}

	pres := idx.ProbeSlotValuePresence(live, ShapeBucketQueryOpts{})
	if !pres.Usable {
		t.Fatalf("expected Usable=true")
	}
	for p := 0; p < len(live); p++ {
		if p == 8 {
			if pres.States[p] != ShapeBucketSlotPresenceAbsent {
				t.Errorf("slot 8 (clean_order): got %v, want Absent", pres.States[p])
			}
			continue
		}
		if pres.States[p] != ShapeBucketSlotPresenceUnknown {
			t.Errorf("slot %d (%s): got %v, want Unknown", p, live[p].FieldName, pres.States[p])
		}
	}

	// Uniform hex hashing: 12-hex "123456789e15" must hash as string, not
	// collide with the 24-digit decimal integer "123456789000000000000000".
	hHex, okHex := CanonicalShapeBucketHash(ShapeBucketSlot{FieldName: "hex_id", Value: "123456789e15"})
	hInt, okInt := CanonicalShapeBucketHash(ShapeBucketSlot{FieldName: "hex_id", Value: "123456789000000000000000"})
	if !okHex || !okInt || hHex == hInt {
		t.Fatalf("expected 12-hex 123456789e15 to hash distinctly from 24-digit integer: okHex=%v okInt=%v same=%v",
			okHex, okInt, hHex == hInt)
	}

	// Undecided recording forces Usable=false (all Unknown).
	withUndecided := append(append([]ShapeBucketExtracted(nil), recs...), ShapeBucketExtracted{Undecided: true})
	idxUnd := buildPresenceTestIndex(t, true, 0, withUndecided, nil, nil)
	presUnd := idxUnd.ProbeSlotValuePresence(live, ShapeBucketQueryOpts{})
	if presUnd.Usable {
		t.Fatalf("expected Usable=false when undecidedRecs > 0")
	}
	for p, st := range presUnd.States {
		if st != ShapeBucketSlotPresenceUnknown {
			t.Errorf("undecided slot %d: got %v, want Unknown", p, st)
		}
	}

	// Empty and nil indexes return Usable=false.
	var nilIdx *ShapeBucketIndex
	if r := nilIdx.ProbeSlotValuePresence(live, ShapeBucketQueryOpts{}); r.Usable {
		t.Fatalf("nil index must return Usable=false")
	}
	emptyIdx := buildPresenceTestIndex(t, true, 0, nil, nil, nil)
	if r := emptyIdx.ProbeSlotValuePresence(live, ShapeBucketQueryOpts{}); r.Usable {
		t.Fatalf("empty index must return Usable=false")
	}
}

func TestProbeSlotValuePresence_ExactOnlyDroppedFirstUnderMaxBytesCap(t *testing.T) {
	// Build 500 recordings with 1 LOW-cardinality safe slot (10 distinct values)
	// + 1 HIGH-cardinality write-only posExactOnly slot (500 distinct values on
	// expires_in), under a tight MaxBytes cap that fits 1 hash column (6,000 B)
	// but NOT 2 hash columns. Even though posExactOnly has MORE distinct values,
	// it MUST be shed first so the safe slot survives and the index stays Complete.
	const n = 500
	recs := make([]ShapeBucketExtracted, n)
	for i := 0; i < n; i++ {
		recs[i] = ShapeBucketExtracted{
			Slots: []ShapeBucketSlot{
				{FieldName: "acct_id", Value: fmt.Sprintf("%d", (i%10)+1), Class: ShapeBucketSlotPlain},
				{FieldName: "expires_in", Value: fmt.Sprintf("%d", i+1), Class: ShapeBucketSlotPlain},
			},
		}
	}
	idx := buildPresenceTestIndex(t, true, 25000, recs, nil, nil)
	if !idx.Complete || idx.Truncated {
		t.Fatalf("expected Complete=true after dropping posExactOnly slot, got Complete=%v Truncated=%v bytes=%d",
			idx.Complete, idx.Truncated, idx.EstimatedBytes())
	}
	if !idx.PosDroppedForSize(1) {
		t.Fatalf("expected posExactOnly slot 1 to be dropped first for size even with higher distinct count")
	}
	if idx.PosDroppedForSize(0) {
		t.Fatalf("expected safe slot 0 to be retained after posExactOnly slot 1 was dropped")
	}
	pres := idx.ProbeSlotValuePresence([]ShapeBucketSlot{
		{FieldName: "acct_id", Value: "999999", Class: ShapeBucketSlotPlain},
		{FieldName: "expires_in", Value: "999999", Class: ShapeBucketSlotPlain},
	}, ShapeBucketQueryOpts{})
	if !pres.Usable {
		t.Fatalf("expected Usable=true")
	}
	if pres.States[0] != ShapeBucketSlotPresenceAbsent {
		t.Errorf("slot 0 (retained safe): got %v, want Absent", pres.States[0])
	}
	if pres.States[1] != ShapeBucketSlotPresenceUnknown {
		t.Errorf("slot 1 (dropped for size): got %v, want Unknown", pres.States[1])
	}
}

func TestProbeSlotValuePresence_SingleRecAndOrderIndependence(t *testing.T) {
	// Single recording: Query returns UseSlowPath, ProbeSlotValuePresence still works.
	single := []ShapeBucketExtracted{
		{
			Slots: []ShapeBucketSlot{
				{FieldName: "day_of_week", Value: "5", Class: ShapeBucketSlotPlain},
				{FieldName: "hex_id", Value: "a1b2c3d4e5f6", Class: ShapeBucketSlotPlain},
			},
		},
	}
	idx1 := buildPresenceTestIndex(t, true, 0, single, nil, nil)
	q1 := idx1.Query([]ShapeBucketSlot{
		{FieldName: "day_of_week", Value: "6", Class: ShapeBucketSlotPlain},
		{FieldName: "hex_id", Value: "deadbeef1234", Class: ShapeBucketSlotPlain},
	}, ShapeBucketQueryOpts{})
	if !q1.UseSlowPath {
		t.Fatalf("NumRecs==1 Query must stay UseSlowPath")
	}
	p1 := idx1.ProbeSlotValuePresence([]ShapeBucketSlot{
		{FieldName: "day_of_week", Value: "6", Class: ShapeBucketSlotPlain},
		{FieldName: "hex_id", Value: "a1b2c3d4e5f6", Class: ShapeBucketSlotPlain},
	}, ShapeBucketQueryOpts{})
	if !p1.Usable || !p1.HasRepresentative || p1.RepresentativeRecIdx != 0 {
		t.Fatalf("unexpected single-rec probe meta: %+v", p1)
	}
	if p1.States[0] != ShapeBucketSlotPresenceAbsent || p1.States[1] != ShapeBucketSlotPresencePresent {
		t.Fatalf("unexpected single-rec states: %+v", p1.States)
	}

	// Order independence for posExactOnly (hour): (NULL, hour) == (hour, NULL), and (order-N, hour) == (hour, order-N).
	recNull := ShapeBucketExtracted{Slots: []ShapeBucketSlot{{FieldName: "hour", IsNullOrAbsent: true}}}
	recHour := ShapeBucketExtracted{Slots: []ShapeBucketSlot{{FieldName: "hour", Value: "14", Class: ShapeBucketSlotPlain}}}
	recOrder := ShapeBucketExtracted{Slots: []ShapeBucketSlot{{FieldName: "hour", Value: "order-1001", Class: ShapeBucketSlotPlain}}}

	for name, pair := range map[string][]ShapeBucketExtracted{
		"null_then_hour":  {recNull, recHour},
		"hour_then_null":  {recHour, recNull},
		"order_then_hour": {recOrder, recHour},
		"hour_then_order": {recHour, recOrder},
	} {
		idx := buildPresenceTestIndex(t, true, 0, pair, nil, nil)
		if !idx.PosExactOnly(0) || !idx.PosUnsafe(0) {
			t.Fatalf("%s: expected PosExactOnly=true PosUnsafe=true", name)
		}
		pHit := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "hour", Value: "14", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{})
		pMiss := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "hour", Value: "22", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{})
		if !pHit.Usable || pHit.States[0] != ShapeBucketSlotPresencePresent {
			t.Fatalf("%s: expected Present for 14, got %+v", name, pHit)
		}
		if !pMiss.Usable || pMiss.States[0] != ShapeBucketSlotPresenceAbsent {
			t.Fatalf("%s: expected Absent for 22, got %+v", name, pMiss)
		}
	}
}

func TestProbeSlotValuePresence_Scale12kConcurrent200Race(t *testing.T) {
	const nRecs = 12000
	recs := make([]ShapeBucketExtracted, nRecs)
	for i := 0; i < nRecs; i++ {
		recs[i] = ShapeBucketExtracted{
			LoginHash: 7,
			Slots: []ShapeBucketSlot{
				{FieldName: "req_uuid", Value: fmt.Sprintf("550e8400-e29b-41d4-a716-%012x", i+1), Class: ShapeBucketSlotPlain},
				{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
				{FieldName: "day_of_week", Value: "5", Class: ShapeBucketSlotPlain},
				{FieldName: "hex_id", Value: fmt.Sprintf("%012x", i+1), Class: ShapeBucketSlotPlain},
				{FieldName: "session_id", Value: fmt.Sprintf("sess:550e8400-e29b-41d4-a716-%012x", i+1), Class: ShapeBucketSlotPlain},
			},
		}
	}
	idx := buildPresenceTestIndex(t, true, DefaultShapeBucketMaxBytes, recs, nil, nil)
	if !idx.Complete || idx.Truncated {
		t.Fatalf("12k write index must stay Complete: Complete=%v Truncated=%v bytes=%d",
			idx.Complete, idx.Truncated, idx.EstimatedBytes())
	}
	if idx.EstimatedBytes() > DefaultShapeBucketMaxBytes {
		t.Fatalf("12k write index exceeded 8 MiB cap: %d > %d", idx.EstimatedBytes(), DefaultShapeBucketMaxBytes)
	}

	const workers = 200
	var wg sync.WaitGroup
	errCh := make(chan string, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			live := []ShapeBucketSlot{
				{FieldName: "req_uuid", Value: fmt.Sprintf("660e8400-e29b-41d4-a716-%012x", id+1), Class: ShapeBucketSlotPlain},
				{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
				{FieldName: "day_of_week", Value: "6", Class: ShapeBucketSlotPlain},
				{FieldName: "hex_id", Value: fmt.Sprintf("deadbeef%04x", id+1), Class: ShapeBucketSlotPlain},
				{FieldName: "session_id", Value: fmt.Sprintf("sess:660e8400-e29b-41d4-a716-%012x", id+1), Class: ShapeBucketSlotPlain},
			}
			pres := idx.ProbeSlotValuePresence(live, ShapeBucketQueryOpts{LoginHash: 7})
			if !pres.Usable {
				errCh <- fmt.Sprintf("worker %d: Usable=false", id)
				return
			}
			if pres.States[0] != ShapeBucketSlotPresenceAbsent ||
				pres.States[1] != ShapeBucketSlotPresenceUnknown ||
				pres.States[2] != ShapeBucketSlotPresenceAbsent ||
				pres.States[3] != ShapeBucketSlotPresenceAbsent ||
				pres.States[4] != ShapeBucketSlotPresenceAbsent {
				errCh <- fmt.Sprintf("worker %d: unexpected states %+v", id, pres.States)
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Error(msg)
	}
}
