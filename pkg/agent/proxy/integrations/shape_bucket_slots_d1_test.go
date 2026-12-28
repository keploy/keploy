package integrations

import (
	"fmt"
	"math/rand"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

// TestShapeBucketSlots_100kRandomUUIDsULIDsHexIDs verifies that 100,000 random
// UUIDs (dashed v4/v7 + dashless + explicit YYYYMMDD date-tail UUIDs), ULIDs,
// and 16..32-char hex IDs are ALWAYS classified as structured IDs (sawUUID=true)
// and NEVER poisoned by date-hint checks even when their random digits happen
// to contain an 8-digit calendar date.
func TestShapeBucketSlots_100kRandomUUIDsULIDsHexIDs(t *testing.T) {
	rng := rand.New(rand.NewSource(20261228))
	const hexChars = "0123456789abcdef"
	const ulidChars = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

	makeRandUUID := func(withDash bool, forceDateTail bool) string {
		var b [16]byte
		for i := range b {
			b[i] = byte(rng.Intn(256))
		}
		// Valid RFC 4122 UUID v4 bits so IsUUID / IsUUIDNoDash always match.
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		s := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]),
			uint16(b[4])<<8|uint16(b[5]),
			uint16(b[6])<<8|uint16(b[7]),
			uint16(b[8])<<8|uint16(b[9]),
			uint64(b[10])<<40|uint64(b[11])<<32|uint64(b[12])<<24|uint64(b[13])<<16|uint64(b[14])<<8|uint64(b[15]),
		)
		if forceDateTail {
			s = s[:24] + "20261228" + s[32:]
		}
		if !withDash {
			s = s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:36]
		}
		return s
	}

	makeRandULID := func() string {
		var buf [26]byte
		buf[0] = '0'
		buf[1] = '1'
		for i := 2; i < 26; i++ {
			buf[i] = ulidChars[rng.Intn(len(ulidChars))]
		}
		return string(buf[:])
	}

	makeRandHexID := func() string {
		// 16..32 hex chars containing at least one digit and one a..f letter.
		lengths := []int{16, 20, 24, 32}
		n := lengths[rng.Intn(len(lengths))]
		buf := make([]byte, n)
		for i := 0; i < n; i++ {
			buf[i] = hexChars[rng.Intn(16)]
		}
		// Guarantee IsHexID requirements (both digit and hex letter, distinct chars).
		buf[0] = 'a'
		buf[1] = '3'
		buf[2] = 'f'
		buf[3] = '7'
		buf[4] = 'c'
		buf[5] = '9'
		return string(buf)
	}

	// Explicit regression case: a UUID whose 12-hex tail contains 20261228.
	bareDateTailCases := []string{
		"550e8400-e29b-41d4-a716-202612280001",
		"550e8400e29b41d4a716202612280001",
	}
	for _, u := range bareDateTailCases {
		_, _, safeT, sawT := classifyShapeBucketSlot(ShapeBucketSlot{FieldName: "id", Value: u}, ShapeBucketSlotSafeOpts{UUIDSafeInView: true})
		_, _, safeF, sawF := classifyShapeBucketSlot(ShapeBucketSlot{FieldName: "id", Value: u}, ShapeBucketSlotSafeOpts{UUIDSafeInView: false})
		if !sawT || !safeT || !sawF || safeF {
			t.Fatalf("date-tail UUID %q misclassified: safeT=%v sawT=%v safeF=%v sawF=%v", u, safeT, sawT, safeF, sawF)
		}
	}
	wrappedDateTailCases := []string{
		"sess:550e8400-e29b-41d4-a716-202612280001",
		"/orders/550e8400-e29b-41d4-a716-202612280001",
	}
	for _, u := range wrappedDateTailCases {
		// In a Plain slot, wrapped UUID tokens are never date-poisoned, report
		// sawUUID=true for posPreferUUID, and never falsely refuse under D1.
		_, _, safeT, sawT := classifyShapeBucketSlot(ShapeBucketSlot{FieldName: "id", Value: u}, ShapeBucketSlotSafeOpts{UUIDSafeInView: true})
		_, _, safeF, sawF := classifyShapeBucketSlot(ShapeBucketSlot{FieldName: "id", Value: u}, ShapeBucketSlotSafeOpts{UUIDSafeInView: false})
		if !sawT || safeT || !sawF || safeF {
			t.Fatalf("wrapped date-tail UUID %q in Plain slot misclassified: safeT=%v sawT=%v safeF=%v sawF=%v", u, safeT, sawT, safeF, sawF)
		}
		// Explicitly tagged ShapeBucketSlotUUID hashes cleanly and follows UUIDSafeInView.
		_, _, expT, expSawT := classifyShapeBucketSlot(ShapeBucketSlot{FieldName: "id", Value: u, Class: ShapeBucketSlotUUID}, ShapeBucketSlotSafeOpts{UUIDSafeInView: true})
		if !expSawT || !expT {
			t.Fatalf("wrapped date-tail UUID %q tagged ShapeBucketSlotUUID misclassified: safe=%v saw=%v", u, expT, expSawT)
		}
	}

	const total = 100000
	checked := 0
	for i := 0; checked < total; i++ {
		var val string
		var kind string
		switch {
		case checked < 40000:
			val = makeRandUUID(true, checked%250 == 0)
			kind = "uuid-dash"
		case checked < 60000:
			val = makeRandUUID(false, checked%250 == 0)
			kind = "uuid-nodash"
		case checked < 80000:
			val = makeRandULID()
			if !dynamicval.IsULID(val) {
				continue
			}
			kind = "ulid"
		default:
			val = makeRandHexID()
			if !dynamicval.IsHexID(val) {
				continue
			}
			kind = "hex"
		}
		checked++
		_, _, safeTrue, sawTrue := classifyShapeBucketSlot(
			ShapeBucketSlot{FieldName: "entity_id", Value: val},
			ShapeBucketSlotSafeOpts{UUIDSafeInView: true},
		)
		_, _, safeFalse, sawFalse := classifyShapeBucketSlot(
			ShapeBucketSlot{FieldName: "entity_id", Value: val},
			ShapeBucketSlotSafeOpts{UUIDSafeInView: false},
		)
		if !sawTrue || !safeTrue || !sawFalse || safeFalse {
			t.Fatalf("iter %d (%s %q): got (safeTrue=%v sawTrue=%v, safeFalse=%v sawFalse=%v), want (true,true,false,true)",
				checked, kind, val, safeTrue, sawTrue, safeFalse, sawFalse)
		}
	}
}

func TestShapeBucketSlots_RefuseUnclearFlagModes(t *testing.T) {
	unclearSlots := []ShapeBucketSlot{
		{FieldName: "order_no", Value: "order-1001"},
		{FieldName: "host", Value: "3f2a9c1b7d4e"},
		{FieldName: "ip", Value: "10.42.0.17"},
		{FieldName: "day_of_week", Value: "5"},
		{FieldName: "batch_no", Value: "202612270001"},
	}
	for _, sl := range unclearSlots {
		// Default (AllowUnclearRefusal=false): MUST be unsafe (never refuse).
		if safe, _ := isShapeBucketSlotSafeWithOpts(sl, ShapeBucketSlotSafeOpts{}); safe {
			t.Fatalf("default AllowUnclearRefusal=false must keep %q=%q unsafe", sl.FieldName, sl.Value)
		}
		// Explicit AllowUnclearRefusal=true: allowed to refuse.
		if safe, _ := isShapeBucketSlotSafeWithOpts(sl, ShapeBucketSlotSafeOpts{
			AllowUnclearRefusal: true,
		}); !safe {
			t.Fatalf("AllowUnclearRefusal=true expected safe for %q=%q", sl.FieldName, sl.Value)
		}
	}

	// Wrapped UUID in a Plain slot MUST ALWAYS report sawUUID=true and NEVER
	// refuse under D1 default (MatchFieldValueVerdict returns VerdictAppMinted),
	// while explicit ShapeBucketSlotUUID follows UUIDSafeInView.
	wrapped := ShapeBucketSlot{FieldName: "key", Value: "sess:550e8400-e29b-41d4-a716-446655440001"}
	if safe, saw := isShapeBucketSlotSafeWithOpts(wrapped, ShapeBucketSlotSafeOpts{
		UUIDSafeInView:      false,
		AllowUnclearRefusal: true,
	}); safe || !saw {
		t.Fatalf("wrapped UUID with UUIDSafeInView=false must be (safe=false, sawUUID=true), got (%v, %v)", safe, saw)
	}
	if safe, saw := isShapeBucketSlotSafeWithOpts(wrapped, ShapeBucketSlotSafeOpts{
		UUIDSafeInView:      true,
		AllowUnclearRefusal: false,
	}); safe || !saw {
		t.Fatalf("wrapped UUID in Plain slot under D1 default must be (safe=false, sawUUID=true), got (%v, %v)", safe, saw)
	}
	wrappedExplicit := wrapped
	wrappedExplicit.Class = ShapeBucketSlotUUID
	if safe, saw := isShapeBucketSlotSafeWithOpts(wrappedExplicit, ShapeBucketSlotSafeOpts{
		UUIDSafeInView:      true,
		AllowUnclearRefusal: false,
	}); !safe || !saw {
		t.Fatalf("explicit ShapeBucketSlotUUID wrapped token with UUIDSafeInView=true must be (safe=true, sawUUID=true), got (%v, %v)", safe, saw)
	}
}
