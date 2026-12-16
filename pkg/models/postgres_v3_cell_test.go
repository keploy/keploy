package models

import (
	"bytes"
	"encoding/base64"
	"encoding/gob"
	"encoding/json"
	"math"
	"math/big"
	"net"
	"net/netip"
	"reflect"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
	yaml "gopkg.in/yaml.v3"
)

func stringPtr(s string) *string { return &s }

// The logical-value PostgresV3Cell round-trips native Go values via
// YAML. Key invariants:
//
//  1. NULL (Value=nil) serializes as YAML null and decodes back to nil.
//  2. Empty string (Value="") serializes as plain "" and stays a
//     distinct value from NULL on decode.
//  3. int64 values round-trip as YAML integers (no type coercion to
//     int or float).
//  4. time.Time values round-trip via YAML !!timestamp.
//  5. []byte values round-trip via !!binary.
//  6. Sequences (PostgresV3Cells) dispatch through the custom
//     UnmarshalYAML for every element, including null ones.

func TestPostgresV3Cell_NullVsEmptyString(t *testing.T) {
	cells := PostgresV3Cells{NullCell(), NewValueCell("")}
	buf, err := yaml.Marshal(cells)
	if err != nil {
		t.Fatal(err)
	}
	// Expect: `- null\n- ""\n` (or similar — yaml.v3 may use `- ~`).
	if !bytes.Contains(buf, []byte("null")) && !bytes.Contains(buf, []byte("~")) {
		t.Errorf("marshalled NULL missing from YAML:\n%s", buf)
	}

	var got PostgresV3Cells
	if err := yaml.Unmarshal(buf, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d cells, want 2", len(got))
	}
	if got[0].Value != nil {
		t.Errorf("cell[0] (NULL) decoded as %v, want nil", got[0].Value)
	}
	if got[1].IsNull() {
		t.Errorf("cell[1] (empty string) decoded as NULL")
	}
	if got[1].Value != "" {
		t.Errorf("cell[1] decoded as %v (type %T), want empty string", got[1].Value, got[1].Value)
	}
}

func TestPostgresV3Cell_IntRoundtrip(t *testing.T) {
	cells := PostgresV3Cells{NewValueCell(int64(246)), NewValueCell(int64(-1)), NewValueCell(int64(9223372036854775807))}
	buf, err := yaml.Marshal(cells)
	if err != nil {
		t.Fatal(err)
	}
	var got PostgresV3Cells
	if err := yaml.Unmarshal(buf, &got); err != nil {
		t.Fatalf("unmarshal:\n%s\nerr: %v", buf, err)
	}
	want := []int64{246, -1, 9223372036854775807}
	for i, w := range want {
		n, ok := got[i].Value.(int64)
		if !ok {
			t.Errorf("cell[%d] type = %T, want int64", i, got[i].Value)
			continue
		}
		if n != w {
			t.Errorf("cell[%d] = %d, want %d", i, n, w)
		}
	}
}

func TestPostgresV3Cell_StringRoundtrip(t *testing.T) {
	cases := []string{"flow", "priority-i23-333b", "", "ünïcödé", "with spaces", "203"}
	cells := make(PostgresV3Cells, len(cases))
	for i, s := range cases {
		cells[i] = NewValueCell(s)
	}
	buf, err := yaml.Marshal(cells)
	if err != nil {
		t.Fatal(err)
	}
	var got PostgresV3Cells
	if err := yaml.Unmarshal(buf, &got); err != nil {
		t.Fatal(err)
	}
	for i, want := range cases {
		s, ok := got[i].Value.(string)
		if !ok {
			t.Errorf("cell[%d] type = %T, want string (yaml was: %s)", i, got[i].Value, buf)
			continue
		}
		if s != want {
			t.Errorf("cell[%d] = %q, want %q", i, s, want)
		}
	}
}

func TestPostgresV3Cell_TimeRoundtrip(t *testing.T) {
	tm := time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC)
	cells := PostgresV3Cells{NewValueCell(tm)}
	buf, err := yaml.Marshal(cells)
	if err != nil {
		t.Fatal(err)
	}
	var got PostgresV3Cells
	if err := yaml.Unmarshal(buf, &got); err != nil {
		t.Fatal(err)
	}
	gotTime, ok := got[0].Value.(time.Time)
	if !ok {
		t.Fatalf("cell[0] type = %T, want time.Time (yaml was: %s)", got[0].Value, buf)
	}
	if !gotTime.Equal(tm) {
		t.Errorf("cell[0] = %v, want %v", gotTime, tm)
	}
}

func TestPostgresV3Cell_BinaryRoundtrip(t *testing.T) {
	raw := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0x01}
	cells := PostgresV3Cells{NewValueCell(raw)}
	buf, err := yaml.Marshal(cells)
	if err != nil {
		t.Fatal(err)
	}
	// Should use !!binary tag for arbitrary bytes.
	if !bytes.Contains(buf, []byte("!!binary")) {
		t.Errorf("expected !!binary tag in YAML:\n%s", buf)
	}
	var got PostgresV3Cells
	if err := yaml.Unmarshal(buf, &got); err != nil {
		t.Fatal(err)
	}
	gotBytes, ok := got[0].Value.([]byte)
	if !ok {
		t.Fatalf("cell[0] type = %T, want []byte", got[0].Value)
	}
	if !bytes.Equal(gotBytes, raw) {
		t.Errorf("cell[0] = %x, want %x", gotBytes, raw)
	}
}

func TestPostgresV3Cell_BoolRoundtrip(t *testing.T) {
	cells := PostgresV3Cells{NewValueCell(true), NewValueCell(false)}
	buf, err := yaml.Marshal(cells)
	if err != nil {
		t.Fatal(err)
	}
	var got PostgresV3Cells
	if err := yaml.Unmarshal(buf, &got); err != nil {
		t.Fatal(err)
	}
	if got[0].Value != true || got[1].Value != false {
		t.Errorf("bool round-trip: got %v, %v", got[0].Value, got[1].Value)
	}
}

func TestPostgresV3Cell_MixedRow(t *testing.T) {
	// Realistic customer_tag row: id int8, created_at timestamptz,
	// created_by varchar, customer_id varchar, tag varchar.
	tm := time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC)
	row := PostgresV3Cells{
		NewValueCell(int64(246)),
		NewValueCell(tm),
		NewValueCell("flow"),
		NewValueCell("11"),
		NewValueCell("priority-i23-333b"),
	}
	buf, err := yaml.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	// This is the human-readable win: no !!binary, no base64.
	if bytes.Contains(buf, []byte("!!binary")) {
		t.Errorf("mixed row unexpectedly used !!binary:\n%s", buf)
	}
	var got PostgresV3Cells
	if err := yaml.Unmarshal(buf, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d cells, want 5", len(got))
	}
	if n, _ := got[0].Value.(int64); n != 246 {
		t.Errorf("cell[0] (id) = %v (%T), want int64(246)", got[0].Value, got[0].Value)
	}
	if tt, _ := got[1].Value.(time.Time); !tt.Equal(tm) {
		t.Errorf("cell[1] (created_at) = %v, want %v", got[1].Value, tm)
	}
	for i, want := range []string{"flow", "11", "priority-i23-333b"} {
		if s, _ := got[2+i].Value.(string); s != want {
			t.Errorf("cell[%d] = %v, want %q", 2+i, got[2+i].Value, want)
		}
	}
}

// JSON round-trip is also needed for MockOutgoing / syncMock paths
// that serialize via JSON. The default encoding/json handles any
// natively — integers become json.Number or float64 depending on
// UseNumber, time.Time becomes RFC3339 string, etc. Pin a minimal
// shape to surface any breakage early.
func TestPostgresV3Cell_JSONRoundtrip_Int(t *testing.T) {
	cell := NewValueCell(int64(246))
	buf, err := json.Marshal(cell.Value)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf) != "246" {
		t.Errorf("JSON int = %s, want 246", buf)
	}
}

func TestPostgresV3Cell_JSONRoundtrip_Null(t *testing.T) {
	cell := NullCell()
	buf, err := json.Marshal(cell.Value)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf) != "null" {
		t.Errorf("JSON null = %s", buf)
	}
}

// ---- Gob round-trip — sidecar-to-agent stream path -------------------

func TestPostgresV3Cell_Gob_AllTypes(t *testing.T) {
	// The recorder sidecar streams mocks to the agent via encoding/gob.
	// Interface{} fields require either gob.Register or a custom
	// (GobEncoder, GobDecoder) pair. PostgresV3Cell implements the
	// pair — this test pins each Go type that can appear in Value.
	cases := []struct {
		name string
		in   any
	}{
		{"null", nil},
		{"int16", int16(246)},
		{"int32", int32(246)},
		{"int64", int64(246)},
		{"uint16", uint16(65000)},
		{"uint32", uint32(4294967295)}, // max oid
		{"uint64", uint64(18446744073709551615)},
		// PG arrays — pgtype hands back []interface{} whose elements
		// are per-OID logical Go types. Mixed primitive types pin the
		// recursive cell encoding (each element re-enters GobEncode
		// via its own tag byte). Listmonk's INSERT INTO lists (...,
		// tags TEXT[], ...) is the regression case: pre-fix, the
		// encoder rejected []interface{} and the recorder dropped
		// the entire mock including its ParameterDescription, so
		// replay served a 0-arg ParseComplete to a 7-arg INSERT.
		{"slice_text_array", []interface{}{"vip", "churn-risk", "active"}},
		{"slice_mixed_types", []interface{}{int32(42), "hello", true, nil, []byte{0x01, 0x02}}},
		{"slice_empty", []interface{}{}},
		{"slice_nested_2d", []interface{}{
			[]interface{}{"a", "b"},
			[]interface{}{"c", "d"},
		}},
		// PG json/jsonb columns: pgtype scans into map[string]interface{}.
		// Listmonk's `settings` table is the regression case — its
		// `value` column is jsonb and the bootstrap query was dropping
		// every mock pre-fix.
		{"jsonb_simple", map[string]interface{}{"name": "vip", "active": true, "count": int32(42)}},
		{"jsonb_empty", map[string]interface{}{}},
		{"jsonb_nested", map[string]interface{}{
			"smtp":     map[string]interface{}{"host": "mail.example.com", "port": int32(25)},
			"app.lang": "en",
			"tags":     []interface{}{"transactional", "marketing"},
		}},
		// Tag 15 — Go untyped `int`. Reachable on yaml.v3 reload of
		// nested integers inside slice / jsonb cells; the recursive
		// PostgresV3Cell.GobEncode would fail-loud without this case.
		{"int_native", 42},
		{"int_zero", 0},
		// Tag 16 — float32 (PG float4). Distinct from float64 above.
		{"float32", float32(3.14)},
		// Tag 17 — pgtype.Numeric. Three flavours pin the wire shape:
		// a typical decimal value, NaN, and an infinity sentinel.
		{"numeric_decimal", pgtype.Numeric{Int: big.NewInt(123456), Exp: -2, Valid: true}},
		{"numeric_nan", pgtype.Numeric{NaN: true, Valid: true}},
		{"numeric_inf", pgtype.Numeric{InfinityModifier: pgtype.Infinity, Valid: true}},
		// Tags 18-29 — proactive close of the §D audit (every type
		// pgtype hands back from a default-registered OID into *any).
		// Fixtures cover the canonical wire shape of each PG type so
		// recorder→replay never fail-louds on a workload we haven't
		// seen yet.
		{"int8", int8(-42)},
		{"interval", pgtype.Interval{Microseconds: 3600_000_000, Days: 7, Months: 1, Valid: true}},
		{"pgtime", pgtype.Time{Microseconds: 12345, Valid: true}},
		{"bits", pgtype.Bits{Bytes: []byte{0xAB, 0xCD}, Len: 16, Valid: true}},
		{"point", pgtype.Point{P: pgtype.Vec2{X: 1.5, Y: 2.5}, Valid: true}},
		{"line", pgtype.Line{A: 1, B: -1, C: 0, Valid: true}},
		{"lseg", pgtype.Lseg{P: [2]pgtype.Vec2{{X: 0, Y: 0}, {X: 3, Y: 4}}, Valid: true}},
		{"box", pgtype.Box{P: [2]pgtype.Vec2{{X: 0, Y: 0}, {X: 1, Y: 1}}, Valid: true}},
		{"path_open", pgtype.Path{P: []pgtype.Vec2{{X: 0, Y: 0}, {X: 1, Y: 1}, {X: 2, Y: 0}}, Closed: false, Valid: true}},
		{"path_closed", pgtype.Path{P: []pgtype.Vec2{{X: 0, Y: 0}, {X: 1, Y: 1}}, Closed: true, Valid: true}},
		{"polygon", pgtype.Polygon{P: []pgtype.Vec2{{X: 0, Y: 0}, {X: 1, Y: 0}, {X: 1, Y: 1}, {X: 0, Y: 1}}, Valid: true}},
		{"circle", pgtype.Circle{P: pgtype.Vec2{X: 5, Y: 5}, R: 2.5, Valid: true}},
		{"tid", pgtype.TID{BlockNumber: 42, OffsetNumber: 7, Valid: true}},
		{"tsvector", pgtype.TSVector{Lexemes: []pgtype.TSVectorLexeme{
			{Word: "cat", Positions: []pgtype.TSVectorPosition{{Position: 1, Weight: pgtype.TSVectorWeightD}}},
			{Word: "fish", Positions: []pgtype.TSVectorPosition{{Position: 2, Weight: pgtype.TSVectorWeightA}}},
		}, Valid: true}},
		{"netip_prefix_v4_host", netip.MustParsePrefix("192.168.1.10/32")},
		{"netip_prefix_v4_net", netip.MustParsePrefix("10.0.0.0/8")},
		{"netip_prefix_v6", netip.MustParsePrefix("2001:db8::/64")},
		{"macaddr_6", net.HardwareAddr{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}},
		{"macaddr_8", net.HardwareAddr{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x00, 0x11}},
		{"hstore", pgtype.Hstore{
			"key1":    stringPtr("value1"),
			"key2":    nil, // SQL NULL inside the hstore
			"empty":   stringPtr(""),
			"unicode": stringPtr("café"),
		}},
		{"range_int4", pgtype.Range[any]{Lower: int32(1), Upper: int32(10), LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true}},
		{"range_empty", pgtype.Range[any]{LowerType: pgtype.Empty, UpperType: pgtype.Empty, Valid: true}},
		{"multirange_int4", pgtype.Multirange[pgtype.Range[any]]{
			{Lower: int32(1), Upper: int32(5), LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true},
			{Lower: int32(10), Upper: int32(20), LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true},
		}},
		{"float64", 3.14},
		{"string", "priority-i23-333b"},
		{"bool", true},
		{"bytes", []byte{0x01, 0x02, 0x03}},
		{"time", time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC)},
		{"raw", PostgresV3CellRaw{Format: 1, Bytes: []byte{0x00, 0x00, 0x00, 0x01}}},
		// Tag 30 — Go [16]uint8 (the underlying shape of uuid.UUID).
		// Regression case: provider-engagement May 2026 — pgx's
		// UUIDArrayCodec returns each `uuid[]` element as a raw
		// [16]uint8, the encoder fell into the default arm with
		// "unsupported Value type [16]uint8", and the streaming HTTP
		// handler exited at the first encode error, silently dropping
		// 22 tests' worth of mocks. Both the bare element and the
		// []interface{}-wrapped slice (the actual uuid[] case) must
		// round-trip cleanly.
		{"uuidBytes_bare", [16]uint8{
			0x11, 0x11, 0x11, 0x11, 0x22, 0x22, 0x33, 0x33,
			0x44, 0x44, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55,
		}},
		{"uuidBytes_array_two", []interface{}{
			[16]uint8{0x11, 0x11, 0x11, 0x11, 0x22, 0x22, 0x33, 0x33,
				0x44, 0x44, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55},
			[16]uint8{0xaa, 0xaa, 0xaa, 0xaa, 0xbb, 0xbb, 0xcc, 0xcc,
				0xdd, 0xdd, 0xee, 0xee, 0xee, 0xee, 0xee, 0xee},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := NewValueCell(tc.in)
			var buf bytes.Buffer
			enc := gob.NewEncoder(&buf)
			if err := enc.Encode(orig); err != nil {
				t.Fatalf("encode: %v", err)
			}
			var got PostgresV3Cell
			if err := gob.NewDecoder(&buf).Decode(&got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			// time.Time equality must use Equal.
			switch want := tc.in.(type) {
			case time.Time:
				tgot, ok := got.Value.(time.Time)
				if !ok || !tgot.Equal(want) {
					t.Errorf("time round-trip: got %v, want %v", got.Value, want)
				}
			case []byte:
				gbs, ok := got.Value.([]byte)
				if !ok || !bytes.Equal(gbs, want) {
					t.Errorf("bytes round-trip: got %v, want %v", got.Value, want)
				}
			case PostgresV3CellRaw:
				gr, ok := got.Value.(PostgresV3CellRaw)
				if !ok || gr.Format != want.Format || !bytes.Equal(gr.Bytes, want.Bytes) {
					t.Errorf("raw round-trip: got %+v, want %+v", got.Value, want)
				}
			case []interface{}:
				// Slice cells (PG arrays) need DeepEqual — `==` on
				// interface-typed slices panics. Each element should
				// have round-tripped via the recursive nested cell
				// encoding, so the rebuilt []interface{} matches the
				// input element-for-element including primitive types,
				// nil, and nested slices for multi-dim arrays.
				if !reflect.DeepEqual(got.Value, want) {
					t.Errorf("slice round-trip: got %#v, want %#v", got.Value, want)
				}
			case map[string]interface{}:
				// JSONB cells — same DeepEqual story as slices, with
				// the additional sort-on-encode determinism property
				// (the gob bytes for the same input map must be
				// stable across runs because Go's map iteration order
				// is randomised).
				if !reflect.DeepEqual(got.Value, want) {
					t.Errorf("jsonb round-trip: got %#v, want %#v", got.Value, want)
				}
			case pgtype.Interval, pgtype.Time, pgtype.Bits, pgtype.Point,
				pgtype.Line, pgtype.Lseg, pgtype.Box, pgtype.Path,
				pgtype.Polygon, pgtype.Circle, pgtype.TID,
				pgtype.TSVector, netip.Prefix, net.HardwareAddr,
				pgtype.Hstore, pgtype.Range[any],
				pgtype.Multirange[pgtype.Range[any]]:
				if !reflect.DeepEqual(got.Value, want) {
					t.Errorf("%T round-trip drift:\n got  %+v\n want %+v", want, got.Value, want)
				}
			case pgtype.Numeric:
				// Numeric needs DeepEqual too — *big.Int can't be
				// compared with `==`. Both sides must agree on Int
				// (numeric value, not pointer identity), Exp, NaN,
				// InfinityModifier, and Valid.
				gn, ok := got.Value.(pgtype.Numeric)
				if !ok {
					t.Fatalf("numeric round-trip: got %T, want pgtype.Numeric", got.Value)
				}
				if gn.NaN != want.NaN || gn.Valid != want.Valid ||
					gn.Exp != want.Exp || gn.InfinityModifier != want.InfinityModifier {
					t.Errorf("numeric meta drift: got %+v, want %+v", gn, want)
				}
				if (gn.Int == nil) != (want.Int == nil) {
					t.Errorf("numeric Int nil-ness drift: got %v, want %v", gn.Int, want.Int)
				}
				if gn.Int != nil && want.Int != nil && gn.Int.Cmp(want.Int) != 0 {
					t.Errorf("numeric Int drift: got %s, want %s", gn.Int.String(), want.Int.String())
				}
			default:
				if got.Value != tc.in {
					t.Errorf("round-trip: got %v (%T), want %v (%T)", got.Value, got.Value, tc.in, tc.in)
				}
			}
		})
	}
}

// TestPostgresV3Cell_Gob_CellsSlice — round-trip a slice of cells.
// The top-level path the recorder hits on every row.
func TestPostgresV3Cell_Gob_CellsSlice(t *testing.T) {
	row := PostgresV3Cells{
		NewValueCell(int64(246)),
		NewValueCell(time.Date(2026, 4, 24, 14, 25, 37, 0, time.UTC)),
		NewValueCell("flow"),
		NullCell(),
		NewValueCell("priority-i24-2bd6"),
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(row); err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got PostgresV3Cells
	if err := gob.NewDecoder(&buf).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != len(row) {
		t.Fatalf("arity: got %d, want %d", len(got), len(row))
	}
	if got[0].Value.(int64) != 246 || got[2].Value.(string) != "flow" || !got[3].IsNull() {
		t.Errorf("mismatch: %+v", got)
	}
}

// TestPostgresV3Cell_RawValue_YAMLtoGobRoundtrip pins the fix for the
// sap_demo_java INSERT ... RETURNING id crash. The recorder stores
// binary int cells that pgtype can't decode (e.g. unknown-OID columns
// where no RowDescription was captured) as PostgresV3CellRaw. YAML
// marshals the struct as `{format: N, bytes: [...]}`. Before the
// UnmarshalYAML fix, the load path decoded this mapping as
// map[string]any, and the subsequent gob round-trip's default
// stringify turned the cell value into a fmt.Sprint of the map —
// which the codec then refused to re-encode, emitting 0 bytes where
// 8-byte binary int8 was expected. This test pins the round-trip
// through both YAML and gob to prevent regressions.
func TestPostgresV3Cell_RawValue_YAMLtoGobRoundtrip(t *testing.T) {
	orig := NewValueCell(PostgresV3CellRaw{Format: 1, Bytes: []byte{0, 0, 0, 0, 0, 0, 0, 6}})

	// YAML marshal + unmarshal — the on-disk mocks.yaml path.
	yb, err := yaml.Marshal(orig)
	if err != nil {
		t.Fatalf("yaml marshal: %v", err)
	}
	var afterYAML PostgresV3Cell
	if err := yaml.Unmarshal(yb, &afterYAML); err != nil {
		t.Fatalf("yaml unmarshal: %v", err)
	}
	raw, ok := afterYAML.Value.(PostgresV3CellRaw)
	if !ok {
		t.Fatalf("yaml round-trip: Value is %T %+v, want PostgresV3CellRaw", afterYAML.Value, afterYAML.Value)
	}
	if raw.Format != 1 || !bytes.Equal(raw.Bytes, []byte{0, 0, 0, 0, 0, 0, 0, 6}) {
		t.Errorf("yaml round-trip mismatch: %+v", raw)
	}

	// Gob encode + decode — the sidecar-to-agent stream path.
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(afterYAML); err != nil {
		t.Fatalf("gob encode: %v", err)
	}
	var afterGob PostgresV3Cell
	if err := gob.NewDecoder(&buf).Decode(&afterGob); err != nil {
		t.Fatalf("gob decode: %v", err)
	}
	raw2, ok := afterGob.Value.(PostgresV3CellRaw)
	if !ok {
		t.Fatalf("gob round-trip: Value is %T %+v, want PostgresV3CellRaw", afterGob.Value, afterGob.Value)
	}
	if raw2.Format != 1 || !bytes.Equal(raw2.Bytes, []byte{0, 0, 0, 0, 0, 0, 0, 6}) {
		t.Errorf("gob round-trip mismatch: %+v", raw2)
	}
}

// Pre-PostgresV3Cell recordings encoded SQL NULL as the printable
// string "~~KEPLOY_PG_NULL~~" inside [][]string Rows. When the new
// binary loads those mocks for replay the sentinel must translate back
// to a proper NULL — otherwise every legacy NULL cell silently turns
// into a real text string, breaking row-level comparisons.
func TestPostgresV3Cell_LegacyNullSentinel_DecodedAsNull(t *testing.T) {
	for _, body := range []string{
		// Double-quoted: yaml.v3 tags as !!str.
		"\"~~KEPLOY_PG_NULL~~\"\n",
		// Plain untagged scalar — same path, different tag branch.
		"~~KEPLOY_PG_NULL~~\n",
	} {
		var c PostgresV3Cell
		if err := yaml.Unmarshal([]byte(body), &c); err != nil {
			t.Fatalf("legacy null sentinel %q unmarshal: %v", body, err)
		}
		if !c.IsNull() {
			t.Errorf("legacy null sentinel %q: Value=%v (type %T), want NULL", body, c.Value, c.Value)
		}
	}
}

// A typed-nil *PostgresV3CellRaw must not crash GobEncode and must
// be treated as SQL NULL across IsNull(), MarshalYAML, and
// GobEncode — otherwise the cell would test as not-NULL via IsNull
// but serialize as NULL through gob, silently breaking NULL-vs-
// empty diffs at replay time.
//
// Defence is two-layered: NewValueCell normalises typed-nil to
// plain nil at construction, and IsNull defensively reports true
// for cells whose Value field still holds a typed-nil (e.g. mocks
// constructed via the struct literal). Both gates must hold.
func TestPostgresV3Cell_TypedNilRawValue_NormalizedToNull(t *testing.T) {
	t.Run("NewValueCell collapses typed-nil to plain nil", func(t *testing.T) {
		cell := NewValueCell((*PostgresV3CellRaw)(nil))
		if cell.Value != nil {
			t.Errorf("NewValueCell typed-nil: Value=%v (type %T), want plain nil", cell.Value, cell.Value)
		}
		if !cell.IsNull() {
			t.Errorf("NewValueCell typed-nil: IsNull()=false, want true")
		}
	})

	t.Run("IsNull catches struct-literal typed-nil", func(t *testing.T) {
		cell := PostgresV3Cell{Value: (*PostgresV3CellRaw)(nil)}
		if !cell.IsNull() {
			t.Error("struct-literal typed-nil cell: IsNull()=false, want true")
		}
	})

	t.Run("Gob round-trip emits as NULL", func(t *testing.T) {
		cell := PostgresV3Cell{Value: (*PostgresV3CellRaw)(nil)}

		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(cell); err != nil {
			t.Fatalf("gob encode of typed-nil *PostgresV3CellRaw must not error: %v", err)
		}
		var got PostgresV3Cell
		if err := gob.NewDecoder(&buf).Decode(&got); err != nil {
			t.Fatalf("gob decode: %v", err)
		}
		if !got.IsNull() || got.Value != nil {
			t.Errorf("typed-nil *PostgresV3CellRaw round-tripped as %v (type %T), want plain-nil NULL", got.Value, got.Value)
		}
	})
}

// yaml.v3 v3.0.1 has an emitter bug for plain strings containing
// embedded tab characters: when the string also has a newline, the
// emitter picks a literal block scalar (`|4-`) and writes the tab byte
// verbatim on a continuation line, which the parser then refuses with
// "found a tab character where an indentation space is expected" once
// the scalar lives inside a sequence (the shape our Rows uses).
// PostgresV3Cell.MarshalYAML has to route those strings through a
// double-quoted scalar instead; this test pins the fix by running a
// catalogue of known-problematic values through a full sequence-of-
// cells round-trip — the exact shape mocks.yaml stores for a row.
func TestPostgresV3Cell_RowRoundTrip_TabInStringSurvives(t *testing.T) {
	tricky := []string{
		"\thello",                 // leading tab
		"hello\tworld",            // embedded tab
		"\n\thello",               // leading newline + tab — the echo-sql failure
		"line1\n\tline2\n\tline3", // block-scalar with tabs
		"trailing\t",              // trailing tab
		" leading space",          // leading whitespace
		"trailing space ",         // trailing whitespace
		"plain no weirdness",      // baseline (should still round-trip)
		"",                        // empty string (distinct from NULL)
	}

	row := make(PostgresV3Cells, len(tricky))
	for i, s := range tricky {
		row[i] = NewValueCell(s)
	}

	buf, err := yaml.Marshal(row)
	if err != nil {
		t.Fatalf("Marshal row with tab-bearing strings: %v", err)
	}
	var decoded PostgresV3Cells
	if err := yaml.Unmarshal(buf, &decoded); err != nil {
		t.Fatalf("Unmarshal re-read failed (yaml.v3 emitter regression?): %v\n--YAML--\n%s", err, buf)
	}
	if len(decoded) != len(tricky) {
		t.Fatalf("cell count: got %d, want %d", len(decoded), len(tricky))
	}
	for i, want := range tricky {
		got, ok := decoded[i].Value.(string)
		if !ok {
			t.Errorf("cell[%d] Value type: got %T, want string (value=%v)", i, decoded[i].Value, decoded[i].Value)
			continue
		}
		if got != want {
			t.Errorf("cell[%d] round-trip: got %q, want %q", i, got, want)
		}
	}
}

// yaml.v3 folds long !!binary scalars onto continuation lines and the
// embedded whitespace bleeds into node.Value; base64.StdEncoding
// rejects that, so UnmarshalYAML strips it before decoding. This test
// feeds a hand-wrapped payload to pin the fix.
func TestPostgresV3Cell_BinaryWithFoldedWhitespace_Decodes(t *testing.T) {
	// yaml-authored payload with a real line wrap inside the scalar —
	// identical in effect to what yaml.v3 emits for long binary cells.
	// The original bytes are the 12-byte sequence below; base64 is
	// "AAECAwQFBgcICQoL", wrapped at position 8 across two lines.
	//
	// The `>` (folded) indicator is deliberate: it joins the two lines
	// with a SPACE, which base64.StdEncoding rejects. A `|` literal
	// block would join with \n, which the decoder happens to skip on
	// its own — so that spelling would pass even with the strip removed
	// and would pin nothing.
	body := "!!binary >\n  AAECAwQF\n  BgcICQoL\n"

	var c PostgresV3Cell
	if err := yaml.Unmarshal([]byte(body), &c); err != nil {
		t.Fatalf("folded !!binary unmarshal: %v", err)
	}
	got, ok := c.Value.([]byte)
	if !ok {
		t.Fatalf("folded !!binary: Value=%v (type %T), want []byte", c.Value, c.Value)
	}
	want := []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B}
	if !bytes.Equal(got, want) {
		t.Errorf("folded !!binary decode: got %x, want %x", got, want)
	}
}

// TestPostgresV3Cell_NonUTF8HstoreRoundTrips covers the sibling of the HTTP
// body defect. scalarStrNode used to stamp an explicit `!!str` on hstore values
// and TSVector lexemes, which makes yaml.v3 hard-fail on invalid UTF-8 — the
// same "cannot marshal invalid UTF-8 data as !!str" that surfaces as a failed
// mock insert. Keys had the mirror-image bug: they encoded fine (yaml.v3
// auto-binarizes an untagged scalar) but decoded back as the BASE64 TEXT,
// silently replacing the key.
//
// The mapping marshalPgHstoreYAML emits is untagged, so a bare
// yaml.Unmarshal into a PostgresV3Cell yields a generic map — hstore is
// reconstructed by decodePgHstoreMapping, which is what this drives.
func TestPostgresV3Cell_NonUTF8HstoreRoundTrips(t *testing.T) {
	binKey := string([]byte{0xff, 0xfe, 0x48, 0x8b})
	binVal := string([]byte{0x1f, 0x8b, 0x08, 0x00})
	if utf8.ValidString(binKey) || utf8.ValidString(binVal) {
		t.Fatal("fixtures must be invalid UTF-8")
	}
	v := binVal
	in := PostgresV3Cell{Value: pgtype.Hstore{binKey: &v}}

	out, err := yaml.Marshal(&in)
	if err != nil {
		t.Fatalf("marshalling a non-UTF-8 hstore failed: %v\n"+
			"  this aborts the mock insert exactly like the HTTP body case did", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		t.Fatalf("unexpected document shape: kind=%d content=%d", doc.Kind, len(doc.Content))
	}
	h, err := decodePgHstoreMapping(doc.Content[0])
	if err != nil {
		t.Fatalf("decodePgHstoreMapping: %v", err)
	}
	gv, present := h[binKey]
	if !present {
		keys := make([]string, 0, len(h))
		for k := range h {
			keys = append(keys, k)
		}
		t.Fatalf("the binary hstore KEY did not round-trip: want % x, got keys %q", binKey, keys)
	}
	if gv == nil || *gv != binVal {
		t.Fatalf("hstore VALUE did not round-trip: want % x", binVal)
	}
}

// TestDecodePgHstoreMapping_FoldedBinaryKey pins the whitespace strip inside
// decodeYAMLScalarKey. yaml.v3 emits binary on one long line, so the sibling
// round-trip test can never produce a folded key on its own — but a mocks.yaml
// may be written by a libyaml-based tool (PyYAML, ruby-psych, which wrap at 80
// columns) or hand-edited. The `>` indicator joins lines with a SPACE, which
// base64.StdEncoding rejects outright; without the strip the decode fails and
// the key silently becomes the raw base64 text, replacing the real hstore key.
func TestDecodePgHstoreMapping_FoldedBinaryKey(t *testing.T) {
	const doc = `? !!binary >-
    //4Ai//+AIv//gCL//4Ai//+AIv//gCL//4Ai//+AIv//gCL//4Ai//+AIv//gCL//4Ai//+AIv/
    /gCL
: some-value
`
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(doc), &node); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	mapping := node.Content[0]
	if got := mapping.Content[0].Value; !bytes.Contains([]byte(got), []byte(" ")) {
		t.Fatalf("fixture must actually fold to a space, otherwise this asserts nothing: %q", got)
	}

	h, err := decodePgHstoreMapping(mapping)
	if err != nil {
		t.Fatalf("decodePgHstoreMapping: %v", err)
	}
	wantKey := string(bytes.Repeat([]byte{0xff, 0xfe, 0x00, 0x8b}, 15))
	v, ok := h[wantKey]
	if !ok {
		keys := make([]string, 0, len(h))
		for k := range h {
			keys = append(keys, k)
		}
		t.Fatalf("a folded !!binary hstore key was not decoded: want % x, got keys %q", wantKey, keys)
	}
	if v == nil || *v != "some-value" {
		t.Fatalf("value for the folded key is wrong: %v", v)
	}
}

// TestScalarKeyNode_TagsBinaryExplicitly pins what scalarKeyNode actually does.
// Round-trip tests cannot: yaml.v3 auto-binarizes an untagged non-UTF-8 scalar
// on emit, so the decoder sees !!binary whether or not this function tags it,
// and deleting the arm leaves every round-trip green. The value of the arm is
// that the tag is stated here rather than inherited from an emitter heuristic,
// so that is what this asserts — at the node, before the emitter runs.
func TestScalarKeyNode_TagsBinaryExplicitly(t *testing.T) {
	binKey := string([]byte{0xff, 0xfe, 0x48, 0x8b})
	if utf8.ValidString(binKey) {
		t.Fatal("fixture must be invalid UTF-8")
	}
	n := scalarKeyNode(binKey)
	if n.Tag != "!!binary" {
		t.Errorf("non-UTF-8 key node tag = %q, want !!binary; the encoding is left to yaml.v3's "+
			"auto-promotion instead of being stated by this package", n.Tag)
	}
	if n.Value != base64.StdEncoding.EncodeToString([]byte(binKey)) {
		t.Errorf("non-UTF-8 key node value is not the base64 payload: %q", n.Value)
	}

	// Valid UTF-8 must stay a plain, readable key — base64-ing everything would
	// "fix" the encoding and ruin the mock files.
	if p := scalarKeyNode("plain"); p.Tag != "" || p.Value != "plain" {
		t.Errorf("a valid UTF-8 key was not left plain: tag=%q value=%q", p.Tag, p.Value)
	}
}

// pgNestedCells are cells whose []byte elements keploy's stores used to
// lose: a bytea[] (with a NULL and an empty element), a nested one, a record
// with an int and a bytea field, and a document holding bytes in an array.
// Their ints are Go ints, as yaml.v3's generic decode reads a nested int.
func pgNestedCells() PostgresV3Cells {
	return PostgresV3Cells{
		NewValueCell([]any{[]byte("ok"), []byte{0xf6, 0x0a}, nil, []byte{}}),
		NewValueCell([]any{[]any{[]byte{0x01}}, []any{[]byte{0x02, 0xff}}}),
		NewValueCell([]any{1, []byte{0xf6, 0x0a, 0xfb}}),
		NewValueCell(map[string]any{"name": "alice", "parts": []any{"a", 2, []byte{0xf6}}}),
	}
}

// An array's, a record's and a document's []byte elements round-trip
// through YAML as bytes (!!binary), not as a sequence of ints that no
// replay can send as the bytes recorded, and gob-encode after the reload.
func TestPostgresV3Cell_YAMLKeepsAnArraysAndARecordsBytes(t *testing.T) {
	in := pgNestedCells()
	body, err := yaml.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if bytes.Count(body, []byte("!!binary")) != 7 {
		t.Fatalf("want each of the 7 byte elements written as bytes:\n%s", body)
	}
	var back PostgresV3Cells
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	if !reflect.DeepEqual(back, in) {
		t.Fatalf("the cells came back as %#v, want %#v\n%s", back, in, body)
	}
	for i, c := range back {
		if _, err := c.GobEncode(); err != nil {
			t.Errorf("cell %d does not gob-encode for the agent after its reload: %v", i, err)
		}
	}
}

// What holds no []byte is written and read exactly as before: an array of
// documents whose keys a pgtype shape has ({"prefix"}, {"bytes", "format"})
// stays those documents, and a document is written as yaml.v3 writes it.
func TestPostgresV3Cell_YAMLWritesWhatHoldsNoBytesAsBefore(t *testing.T) {
	doc := []any{map[string]any{"prefix": "img_"}, map[string]any{"format": "png", "bytes": 2048}}
	want, err := yaml.Marshal([]any{doc})
	if err != nil {
		t.Fatal(err)
	}
	body, err := yaml.Marshal(PostgresV3Cells{NewValueCell(doc)})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(body) != string(want) {
		t.Errorf("written as\n%s\nwant, as before,\n%s", body, want)
	}
	var back PostgresV3Cells
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("an array of such documents does not load: %v", err)
	}
	if !reflect.DeepEqual(back[0].Value, doc) {
		t.Errorf("it came back as %#v, want %#v", back[0].Value, doc)
	}
}

// A mock written before, a bytea[] element as a sequence of ints, still
// loads as those ints, and still gob-encodes for the agent.
func TestPostgresV3Cell_AnOlderMocksIntSequenceElementStillLoads(t *testing.T) {
	var back PostgresV3Cells
	if err := yaml.Unmarshal([]byte("- - - 111\n    - 107\n  - - 1\n    - 2\n"), &back); err != nil {
		t.Fatalf("an older mock's int-sequence element does not load: %v", err)
	}
	want := PostgresV3Cells{NewValueCell([]any{[]any{111, 107}, []any{1, 2}})}
	if !reflect.DeepEqual(back, want) {
		t.Fatalf("it loaded as %#v, want %#v", back, want)
	}
	if _, err := back[0].GobEncode(); err != nil {
		t.Errorf("it does not gob-encode for the agent: %v", err)
	}
}

// An aliased !!binary element, as a hand-edited mock may carry, reads back
// as bytes like any other.
func TestPostgresV3Cell_YAMLAliasedBinaryElementIsBytes(t *testing.T) {
	var back PostgresV3Cells
	if err := yaml.Unmarshal([]byte("- - &b !!binary b2s=\n  - *b\n"), &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if want := (PostgresV3Cells{NewValueCell([]any{[]byte("ok"), []byte("ok")})}); !reflect.DeepEqual(back, want) {
		t.Fatalf("it loaded as %#v, want %#v", back, want)
	}
}

// A text element that is not valid UTF-8 (a binary-format text[] element or
// a record's text field from a non-UTF-8 database) is a string yaml.v3
// writes as !!binary, as a released keploy wrote it. It reads back as its
// bytes, as such a top-level text cell already does; the codec encodes a
// text element held as bytes to the same wire bytes.
func TestPostgresV3Cell_AnInvalidUTF8TextElementReadsBackAsItsBytes(t *testing.T) {
	body, err := yaml.Marshal(PostgresV3Cells{NewValueCell([]any{"caf\xe9", "ok"})})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := "- - !!binary Y2Fm6Q==\n  - ok\n"; string(body) != want {
		t.Fatalf("written as %q, want, as before, %q", body, want)
	}
	var back PostgresV3Cells
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if want := (PostgresV3Cells{NewValueCell([]any{[]byte("caf\xe9"), "ok"})}); !reflect.DeepEqual(back, want) {
		t.Fatalf("it loaded as %#v, want %#v", back, want)
	}
	var top PostgresV3Cells
	if err := yaml.Unmarshal([]byte("- !!binary Y2Fm6Q==\n"), &top); err != nil || !reflect.DeepEqual(top[0].Value, []byte("caf\xe9")) {
		t.Fatalf("a top-level one loaded as %#v (%v), want its bytes", top, err)
	}
}

// pgUUIDArrayCells are a uuid[], a macaddr[] and a bit[] cell as pgx scans
// them (each element a [16]uint8, a net.HardwareAddr, a pgtype.Bits), and
// documents with a "uuid" key holding text, at the top and inside an
// array.
func pgUUIDArrayCells() PostgresV3Cells {
	u1 := [16]uint8{0xa0, 0xee, 0xbc, 0x99, 0x9c, 0x0b, 0x4e, 0xf8, 0xbb, 0x6d, 0x6b, 0xb9, 0xbd, 0x38, 0x0a, 0x11}
	u2 := [16]uint8{0xb0, 0xee, 0xbc, 0x99, 0x9c, 0x0b, 0x4e, 0xf8, 0xbb, 0x6d, 0x6b, 0xb9, 0xbd, 0x38, 0x0a, 0x12}
	return PostgresV3Cells{
		NewValueCell([]any{u1, nil, u2}),
		NewValueCell([]any{net.HardwareAddr{0x08, 0x00, 0x2b, 0x01, 0x02, 0x03}, nil}),
		NewValueCell([]any{pgtype.Bits{Bytes: []byte{0xa0}, Len: 3, Valid: true}, nil}),
		NewValueCell(map[string]any{"uuid": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}),
		NewValueCell([]any{map[string]any{"uuid": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}}),
	}
}

// A document in an array with the keys of a macaddr or a bit element's
// mapping, its values text (an application's jsonb can hold such keys),
// reads back as that document: only a !!binary value makes it the element.
// And a document with a uuid's 16 bytes under "uuid" and other keys is the
// document, not the uuid: an element's mapping holds no other key.
func TestPostgresV3Cell_YAMLDocumentsWithAnElementsKeysStayDocuments(t *testing.T) {
	doc := []any{
		map[string]any{"macaddr": "CAArAQID"},
		map[string]any{"bytes": "oA==", "len": 3, "valid": true},
		map[string]any{"uuid": make([]byte, 16), "name": "x"},
	}
	body, err := yaml.Marshal(PostgresV3Cells{NewValueCell(doc)})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back PostgresV3Cells
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	if !reflect.DeepEqual(back[0].Value, doc) {
		t.Errorf("it came back as %#v, want %#v\n%s", back[0].Value, doc, body)
	}
}

// A raw cell whose format is an alias of an anchored integer, as a
// hand-edited mock can hold, reads back as the raw cell.
func TestPostgresV3Cell_YAMLAliasedRawCellFormatIsTheRawCell(t *testing.T) {
	var back PostgresV3Cells
	if err := yaml.Unmarshal([]byte("- &fmt 1\n- {format: *fmt, bytes: [1, 2]}\n"), &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if want := (PostgresV3CellRaw{Format: 1, Bytes: []byte{1, 2}}); len(back) != 2 || !reflect.DeepEqual(back[1].Value, want) {
		t.Fatalf("it read back as %#v, want %#v", back, want)
	}
}

// A uuid[], macaddr[] and bit[] cell's elements round-trip through YAML as
// the values pgx scanned, not as sequences of ints (or mappings) no codec
// encodes back for the client, and a document's "uuid" text stays the
// document's.
func TestPostgresV3Cell_YAMLKeepsAUUIDArraysElements(t *testing.T) {
	in := pgUUIDArrayCells()
	body, err := yaml.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back PostgresV3Cells
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	if !reflect.DeepEqual(back, in) {
		t.Fatalf("the cells came back as %#v, want %#v\n%s", back, in, body)
	}
	for i, c := range back {
		if _, err := c.GobEncode(); err != nil {
			t.Errorf("cell %d does not gob-encode for the agent after its reload: %v", i, err)
		}
	}
}

// The documents pgDocumentCells holds read back from YAML as they are: a
// top-level document with a prefix's, a macaddr's, a raw cell's, a bit
// string's, a time's or an interval's keys and other kinds of value (a
// {"prefix": "img_"}, a {"format": "png", "bytes": 2048}, a document
// holding bytes under a raw cell's keys) failed the mock's load, taken
// for that type.
func TestPostgresV3Cell_YAMLDocumentsKeepTheirObjects(t *testing.T) {
	for i, c := range pgDocumentCells() {
		c = NewValueCell(yamlInts(c.Value))
		body, err := yaml.Marshal(PostgresV3Cells{c})
		if err != nil {
			t.Fatalf("cell %d: marshal: %v", i, err)
		}
		var back PostgresV3Cells
		if err := yaml.Unmarshal(body, &back); err != nil {
			t.Errorf("cell %d: unmarshal: %v\n%s", i, err, body)
			continue
		}
		if !reflect.DeepEqual(back, PostgresV3Cells{c}) {
			t.Errorf("cell %d came back as %#v, want %#v\n%s", i, back[0].Value, c.Value, body)
		}
	}
}

// yamlInts is v with each int64 in it an int, as yaml.v3's generic decode
// reads an integer.
func yamlInts(v any) any {
	switch x := v.(type) {
	case int64:
		return int(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = yamlInts(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = yamlInts(e)
		}
		return out
	}
	return v
}

// pgYAMLScalars are values yaml.v3 wrote in a form that read back as
// another value: a float8's or float4's -0 (written -0, read as the
// integer 0), a BC time and one past year 9999 (written as untagged text
// no YAML timestamp matches, read as that text), and a time in a zone
// whose offset has seconds (the recorder's local zone before 1900, a
// local mean time: written with its offset in minutes, read back seconds
// off).
func pgYAMLScalars() []any {
	lmt := time.FixedZone("LMT", 19270) // +05:21:10
	return []any{
		math.Copysign(0, -1),
		float32(math.Copysign(0, -1)),
		time.Date(-43, 3, 15, 12, 0, 0, 0, time.UTC),
		time.Date(-4712, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(12345, 6, 7, 1, 2, 3, 500_000_000, time.UTC),
		time.Date(1800, 1, 1, 0, 0, 0, 0, lmt),
		time.Date(-43, 3, 15, 12, 0, 0, 0, lmt),
	}
}

// sameYAMLScalar reports whether got is want as it reads back: the same
// float with its sign (a float32 reads back as a float64), or the same
// instant.
func sameYAMLScalar(got, want any) bool {
	switch w := want.(type) {
	case float64:
		g, ok := got.(float64)
		return ok && g == w && math.Signbit(g) == math.Signbit(w)
	case float32:
		g, ok := got.(float64)
		return ok && g == float64(w) && math.Signbit(g) == math.Signbit(float64(w))
	case time.Time:
		g, ok := got.(time.Time)
		return ok && g.Equal(w)
	}
	return false
}

// Each such value reads back from mocks.yaml as itself, alone, as an
// array's element, as a record's field and as a range's and a
// multirange's bound: the replay wrote 0 for a -0, sent a BC timestamp's
// RFC 3339 text, and shifted a pre-1900 time.
func TestPostgresV3Cell_YAMLKeepsNegativeZeroAndTimesYAMLCannotWrite(t *testing.T) {
	for _, v := range pgYAMLScalars() {
		in := PostgresV3Cells{
			NewValueCell(v),
			NewValueCell([]any{int64(1), v}),
			NewValueCell(map[string]any{"oids": []any{int64(1)}, "fields": []any{v}}),
			NewValueCell(pgtype.Range[any]{Lower: v, LowerType: pgtype.Inclusive, UpperType: pgtype.Unbounded, Valid: true}),
			NewValueCell(pgtype.Multirange[pgtype.Range[any]]{{Upper: v, LowerType: pgtype.Unbounded, UpperType: pgtype.Exclusive, Valid: true}}),
			// A range as an array's element and a record's field, and a
			// multirange as an array's element.
			NewValueCell([]any{pgtype.Range[any]{Lower: v, LowerType: pgtype.Inclusive, UpperType: pgtype.Unbounded, Valid: true}}),
			NewValueCell(map[string]any{"oids": []any{int64(3910)}, "fields": []any{pgtype.Range[any]{Lower: v, LowerType: pgtype.Inclusive, UpperType: pgtype.Unbounded, Valid: true}}}),
			NewValueCell([]any{pgtype.Multirange[pgtype.Range[any]]{{Upper: v, LowerType: pgtype.Unbounded, UpperType: pgtype.Exclusive, Valid: true}}}),
		}
		body, err := yaml.Marshal(in)
		if err != nil {
			t.Fatalf("%#v: marshal: %v", v, err)
		}
		var back PostgresV3Cells
		if err := yaml.Unmarshal(body, &back); err != nil {
			t.Fatalf("%#v: unmarshal: %v\n%s", v, err, body)
		}
		got := []any{back[0].Value, nil, nil, nil, nil, nil, nil, nil}
		if a, ok := back[1].Value.([]any); ok && len(a) == 2 {
			got[1] = a[1]
		}
		if m, ok := back[2].Value.(map[string]any); ok {
			if f, ok := m["fields"].([]any); ok && len(f) == 1 {
				got[2] = f[0]
			}
		}
		if r, ok := back[3].Value.(pgtype.Range[any]); ok {
			got[3] = r.Lower
		}
		// A multirange reads back as its ranges' mappings, which the
		// codec makes ranges of.
		if mr, ok := back[4].Value.([]any); ok && len(mr) == 1 {
			if r, ok := mr[0].(map[string]any); ok {
				got[4] = r["upper"]
			}
		}
		// A nested range reads back as its mapping, a nested multirange
		// as its ranges' mappings.
		bound := func(x any, key string) any {
			if m, ok := x.(map[string]any); ok {
				return m[key]
			}
			return nil
		}
		if a, ok := back[5].Value.([]any); ok && len(a) == 1 {
			got[5] = bound(a[0], "lower")
		}
		if m, ok := back[6].Value.(map[string]any); ok {
			if f, ok := m["fields"].([]any); ok && len(f) == 1 {
				got[6] = bound(f[0], "lower")
			}
		}
		if a, ok := back[7].Value.([]any); ok && len(a) == 1 {
			if mr, ok := a[0].([]any); ok && len(mr) == 1 {
				got[7] = bound(mr[0], "upper")
			}
		}
		for i, g := range got {
			if !sameYAMLScalar(g, v) {
				t.Errorf("%#v (cell %d) came back as %#v\n%s", v, i, g, body)
			}
		}
	}
}

// A time of a year 0 (1 BC) to 9999 in a zone of whole minutes is
// written as before: a plain YAML timestamp, as a release before this one
// reads back as a time.
func TestPostgresV3Cell_YAMLWritesAnOrdinaryTimeAsBefore(t *testing.T) {
	for _, v := range []time.Time{
		time.Date(2024, 1, 2, 3, 4, 5, 0, time.FixedZone("", 19800)),
		time.Date(0, 5, 6, 7, 8, 9, 123456789, time.UTC),
		time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
	} {
		want, err := yaml.Marshal([]any{v})
		if err != nil {
			t.Fatal(err)
		}
		body, err := yaml.Marshal(PostgresV3Cells{NewValueCell(v)})
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != string(want) {
			t.Errorf("%v written as\n%s\nwant, as before,\n%s", v, body, want)
		}
	}
}

// pgGeomFloats is the coordinates of x, a geometric value as a cell holds
// it or the mapping an array's element reads back as, in field order.
func pgGeomFloats(x any) []float64 {
	var out []float64
	vec := func(v pgtype.Vec2) { out = append(out, v.X, v.Y) }
	switch g := x.(type) {
	case float64:
		out = append(out, g)
	case int64:
		out = append(out, float64(g))
	case pgtype.Point:
		vec(g.P)
	case pgtype.Line:
		out = append(out, g.A, g.B, g.C)
	case pgtype.Lseg:
		vec(g.P[0])
		vec(g.P[1])
	case pgtype.Box:
		vec(g.P[0])
		vec(g.P[1])
	case pgtype.Path:
		for _, p := range g.P {
			vec(p)
		}
	case pgtype.Polygon:
		for _, p := range g.P {
			vec(p)
		}
	case pgtype.Circle:
		vec(g.P)
		out = append(out, g.R)
	case []any:
		for _, e := range g {
			out = append(out, pgGeomFloats(e)...)
		}
	case map[string]any:
		for _, k := range []string{"p", "x", "y", "a", "b", "c", "r"} {
			if e, ok := g[k]; ok {
				out = append(out, pgGeomFloats(e)...)
			}
		}
	}
	return out
}

// sameFloatBits reports whether got and want are the same floats: equal
// bits, or both NaN.
func sameFloatBits(got, want []float64) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if math.IsNaN(got[i]) && math.IsNaN(want[i]) {
			continue
		}
		if math.Float64bits(got[i]) != math.Float64bits(want[i]) {
			return false
		}
	}
	return true
}

// A geometric value's -0, NaN and infinite coordinates read back from
// mocks.yaml as themselves, alone and as an array's element: a -0 came
// back as 0, and a NaN or infinity failed the mock file's load.
func TestPostgresV3Cell_YAMLKeepsAGeometricValuesSpecialFloats(t *testing.T) {
	for _, f := range []float64{math.Copysign(0, -1), math.NaN(), math.Inf(1), math.Inf(-1)} {
		for _, g := range []any{
			pgtype.Point{P: pgtype.Vec2{X: f, Y: 1.5}, Valid: true},
			pgtype.Line{A: 1.5, B: f, C: -2.5, Valid: true},
			pgtype.Lseg{P: [2]pgtype.Vec2{{X: f, Y: 1.5}, {X: 2.5, Y: f}}, Valid: true},
			pgtype.Box{P: [2]pgtype.Vec2{{X: 2.5, Y: f}, {X: f, Y: 1.5}}, Valid: true},
			pgtype.Path{P: []pgtype.Vec2{{X: f, Y: 1.5}, {X: 2.5, Y: 3.5}}, Closed: true, Valid: true},
			pgtype.Polygon{P: []pgtype.Vec2{{X: 1.5, Y: f}, {X: 2.5, Y: 3.5}}, Valid: true},
			pgtype.Circle{P: pgtype.Vec2{X: f, Y: 1.5}, R: f, Valid: true},
		} {
			in := PostgresV3Cells{NewValueCell(g), NewValueCell([]any{g})}
			body, err := yaml.Marshal(in)
			if err != nil {
				t.Fatalf("%#v: marshal: %v", g, err)
			}
			// Written as YAML writes a float (.nan, .inf, -.inf, -0.0), as
			// a release before this one reads it.
			if bytes.Contains(body, []byte("NaN")) || bytes.Contains(body, []byte("Inf")) {
				t.Errorf("%#v written as no YAML float:\n%s", g, body)
			}
			var back PostgresV3Cells
			if err := yaml.Unmarshal(body, &back); err != nil {
				t.Errorf("%#v: unmarshal: %v\n%s", g, err, body)
				continue
			}
			want := pgGeomFloats(g)
			// A point, lseg, box or polygon reads back as its mapping,
			// which the codec makes the value of the column's type.
			if !sameFloatBits(pgGeomFloats(back[0].Value), want) {
				t.Errorf("%#v came back as %#v\n%s", g, back[0].Value, body)
			}
			if got := pgGeomFloats(back[1].Value); !sameFloatBits(got, want) {
				t.Errorf("%#v as an element came back as %#v\n%s", g, back[1].Value, body)
			}
		}
	}
}

// A geometric cell's non-finite coordinate as mocks.yaml wrote it before
// (NaN, +Inf, -Inf tagged !!float, which yaml.v3 does not read as one)
// loads, and its -0 (-0 tagged !!float, which yaml.v3 reads as 0) reads
// back as -0.
func TestPostgresV3Cell_YAMLReadsAnOlderGeometricNonFiniteCoordinate(t *testing.T) {
	body := `- p:
    x: !!float NaN
    y: !!float +Inf
  valid: true
- a: !!float -Inf
  b: !!float 1
  c: !!float -0
  valid: true
`
	var back PostgresV3Cells
	if err := yaml.Unmarshal([]byte(body), &back); err != nil {
		t.Fatalf("an older mock's geometric cell does not load: %v", err)
	}
	// A point reads back as its mapping, which the codec makes a point.
	if got := pgGeomFloats(back[0].Value); !sameFloatBits(got, []float64{math.NaN(), math.Inf(1)}) {
		t.Errorf("point loaded as %#v", back[0].Value)
	}
	if _, ok := back[1].Value.(pgtype.Line); !ok || !sameFloatBits(pgGeomFloats(back[1].Value), []float64{math.Inf(-1), 1, math.Copysign(0, -1)}) {
		t.Errorf("line loaded as %#v", back[1].Value)
	}
}

// An integer past int64 (an xid8 from 2^63) reads back from mocks.yaml and
// the JSON mock store as the uint64 it is, alone and as an array's
// element: mocks.yaml failed the file's load, and JSON read it as a
// float64, rounded.
func TestPostgresV3Cell_KeepsAUint64PastInt64(t *testing.T) {
	for _, u := range []uint64{1 << 63, math.MaxUint64, 1<<63 + 1} {
		in := PostgresV3Cells{NewValueCell(u), NewValueCell([]any{u, nil})}
		want := PostgresV3Cells{NewValueCell(u), NewValueCell([]any{u, nil})}
		yb, err := yaml.Marshal(in)
		if err != nil {
			t.Fatalf("%d: yaml marshal: %v", u, err)
		}
		var back PostgresV3Cells
		if err := yaml.Unmarshal(yb, &back); err != nil || !reflect.DeepEqual(back, want) {
			t.Errorf("%d: mocks.yaml read back %#v, %v\n%s", u, back, err, yb)
		}
		jb, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("%d: json marshal: %v", u, err)
		}
		back = nil
		if err := json.Unmarshal(jb, &back); err != nil || !reflect.DeepEqual(back, want) {
			t.Errorf("%d: JSON read back %#v, %v\n%s", u, back, err, jb)
		}
	}
}

// A whole float from 2^63 (1e19) and a -0, alone, as an array's element
// and as a record's field, read back from the JSON mock store as the float
// they are: encoding/json wrote 1e19 in all its digits, which read back as
// a uint64 that no float8 or float4 encodes, and -0 as -0, which read back
// as the integer 0. They are written as JSON numbers, in no $pgtype
// wrapper, which a released keploy reads as a document.
func TestPostgresV3Cell_JSONKeepsAWholeFloatPastInt64(t *testing.T) {
	for _, f := range []float64{1 << 63, 1e19, 9.3e18, 1.8446744073709552e19, math.MaxFloat64, math.Copysign(0, -1)} {
		for _, v := range []any{f, float32(f)} {
			if g, ok := v.(float32); ok && math.IsInf(float64(g), 0) {
				continue
			}
			want := v
			if g, ok := v.(float32); ok {
				want = float64(g)
			}
			in := PostgresV3Cells{
				NewValueCell(v),
				NewValueCell([]any{v, nil}),
				NewValueCell(map[string]any{"oids": []any{int64(701)}, "fields": []any{v}}),
			}
			b, err := json.Marshal(in)
			if err != nil {
				t.Fatalf("%v: marshal: %v", v, err)
			}
			if bytes.Contains(b, []byte("$pgtype")) {
				t.Errorf("%T %v written in a wrapper: %s", v, v, b)
			}
			var back PostgresV3Cells
			if err := json.Unmarshal(b, &back); err != nil {
				t.Fatalf("%v: unmarshal: %v\n%s", v, err, b)
			}
			got := []any{back[0].Value, nil, nil}
			if a, ok := back[1].Value.([]any); ok && len(a) == 2 {
				got[1] = a[0]
			}
			if m, ok := back[2].Value.(map[string]any); ok {
				if fs, ok := m["fields"].([]any); ok && len(fs) == 1 {
					got[2] = fs[0]
				}
			}
			for i, g := range got {
				gf, ok := g.(float64)
				if !ok || math.Float64bits(gf) != math.Float64bits(want.(float64)) {
					t.Errorf("%T %v (cell %d) came back as %#v\n%s", v, v, i, g, b)
				}
			}
		}
	}
}

// A !pg/timestamp scalar that is no time fails the mock's load, alone, in
// an array and as a range's bound: only keploy writes the tag, so it is a
// corrupt mock, which loaded as the scalar's text.
func TestPostgresV3Cell_YAMLACorruptTimestampFails(t *testing.T) {
	for _, body := range []string{
		"- !pg/timestamp garbage\n",
		"- [1, !pg/timestamp garbage]\n",
		"- lower: !pg/timestamp garbage\n  upper: null\n  lowertype: 105\n  uppertype: 85\n  valid: true\n",
	} {
		var back PostgresV3Cells
		if err := yaml.Unmarshal([]byte(body), &back); err == nil {
			t.Errorf("%q loaded as %#v", body, back)
		}
	}
}
