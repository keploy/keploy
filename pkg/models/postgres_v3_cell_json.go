package models

// JSON marshalling for PostgresV3Cell. Mirrors MarshalYAML / UnmarshalYAML
// in postgres_v3_cell.go but emits JSON. The two formats are independent
// (keploy reads back whatever it wrote — there is no cross-format mock
// compatibility constraint), so the JSON shape is chosen for clean
// round-trip rather than parallel byte equivalence with YAML.
//
// Why this exists: pre-fix, json.Marshal fell back to the default
// reflective struct encoder, which emitted every cell as `{"Value": x}`
// (the literal Go field name) instead of the unwrapped logical value.
// The postgres-v3 replay matcher reconstructs DataRow bytes by
// type-switching on Cell.Value, so a struct-wrapped cell decoded back
// as `map[string]any{"Value": ...}` produced empty rows from
// `INSERT … RETURNING *`, surfacing as `ArrayIndexOutOfBoundsException`
// in JDBC clients (pgjdbc's `ByteConverter.int8`). All 270 test-set-1
// failures on samples-java/spring-petclinic-rest fanned out from this
// single seam.
//
// Round-trip strategy:
//   * Unambiguous pgtype shapes (Numeric, Interval, Time, Bits, Line,
//     Path, Circle, TID, TSVector, Range, netip.Prefix, HardwareAddr,
//     PostgresV3CellRaw) use canonical-key-set probing — same dispatch
//     as decodePgUntaggedMapping in the YAML path.
//   * Ambiguous shapes (Point/Lseg/Box/Polygon all match `{p, valid}`;
//     Hstore is open-keyed; Multirange is a sequence; binary and
//     timestamp scalars are indistinguishable from string in JSON) carry
//     a `$pgtype` discriminator so the decoder can route without a tag
//     system. The discriminator is keploy-internal and not visible in
//     YAML output.
//   * An array cell holding, at any depth, a value JSON has no value for
//     (a time, a pgtype struct other than a bit string, or a non-finite
//     float: jsonTypedElems) is written in a `$pgtype: array` wrapper,
//     each element as a cell of its type is; any other array as the plain
//     list it is (an inet[] as its texts, which the load reads back as
//     inets by its column's type: pgTypedValue), a -0 or a whole float from 2^63 in it written
//     as a JSON number that reads back as that float (floatToJSON), as a
//     released keploy reads it too. The codec's array map (other
//     dimensions or lower bounds) and record map are written in a
//     `$pgtype: array` or `$pgtype: record` wrapper when they hold such a
//     value or a bit string (typedMapToJSON); otherwise as the plain map
//     they are. An object of other keys than a wrapper's is a document,
//     whatever its $pgtype (jsonKeysAre).
//   * A json array document a codec older than the []byte one decoded to
//     []any, or a document map in a record's field, cannot be told from an
//     array cell or a record's value: one holding a non-finite float (or,
//     in a wrapped array or record, beside a value that is wrapped) is
//     wrapped too, and its objects read back as the cells they match.
//   * json.Decoder.UseNumber preserves int-vs-float identity through the
//     untyped parse — without it every JSON number returns as float64
//     and integer cells lose their Go-type identity.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// jsonPgTypeKey is the discriminator field for ambiguous shapes whose
// canonical-key set isn't uniquely identifying on its own. The leading
// dollar sign keeps it lexically distinct from any pgtype field name
// (none of which use `$` in YAML's emitted form either).
const jsonPgTypeKey = "$pgtype"

// jsonPgType discriminator values. These are keploy-internal — only the
// JSON path emits / consumes them — so they don't have a YAML twin.
const (
	jsonPgTypeBinary     = "binary"
	jsonPgTypeTimestamp  = "timestamp"
	jsonPgTypePoint      = "point"
	jsonPgTypeLseg       = "lseg"
	jsonPgTypeBox        = "box"
	jsonPgTypePolygon    = "polygon"
	jsonPgTypeHstore     = "hstore"
	jsonPgTypeMultirange = "multirange"
	// jsonPgTypeArray wraps an array cell holding an element JSON has no
	// value for (jsonTypedElems): its elements, each written as a cell of
	// its type is.
	jsonPgTypeArray = "array"
	// jsonPgTypeRecord wraps a record cell (the codec's {"oids",
	// "fields"} map) holding a field JSON has no value for: its field
	// types and its fields, each written as a cell of its type is.
	jsonPgTypeRecord = "record"
	// jsonPgTypeFloat wraps non-finite float64/float32 cells.
	// encoding/json errors on math.NaN()/±Inf with "json: unsupported
	// value: NaN", so a DOUBLE PRECISION / REAL column landing on NaN or
	// ±Infinity (Postgres accepts both) would otherwise abort the whole
	// mock-record pipeline. Other floats emit as bare JSON numbers (a -0
	// as -0.0, floatToJSON) — only NaN/±Inf take the envelope.
	jsonPgTypeFloat = "float"
)

// MarshalJSON dispatches by the cell's logical value type, building a
// json-friendly Go value (map[string]any / []any / scalar) and handing
// it to encoding/json. The output for unambiguous pgtype shapes mirrors
// YAML's canonical-key mapping; ambiguous shapes carry a `$pgtype`
// discriminator (see file-level docstring).
func (c PostgresV3Cell) MarshalJSON() ([]byte, error) {
	return json.Marshal(cellValueToJSON(c.Value))
}

// cellValueToJSON converts an arbitrary cell value into a Go value
// whose json.Marshal output is the canonical JSON shape for that
// pgtype. Recursive in pgtype.Range / Multirange so nested cells go
// through the same dispatch.
func cellValueToJSON(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []byte:
		// Top-level binary cell. JSON's reflective default for []byte
		// is a base64 string indistinguishable from a regular string,
		// so wrap with a discriminator that survives the round trip.
		return map[string]any{
			jsonPgTypeKey: jsonPgTypeBinary,
			"data":        base64.StdEncoding.EncodeToString(x),
		}
	case time.Time:
		// RFC 3339 writes an offset in whole minutes: a time in a zone
		// whose offset has seconds is written in UTC (wholeMinuteZone).
		return map[string]any{
			jsonPgTypeKey: jsonPgTypeTimestamp,
			"value":       wholeMinuteZone(x).Format(time.RFC3339Nano),
		}
	case pgtype.Numeric:
		intStr := ""
		if x.Int != nil {
			intStr = x.Int.String()
		}
		return map[string]any{
			"int":              intStr,
			"exp":              int64(x.Exp),
			"nan":              x.NaN,
			"infinitymodifier": int64(x.InfinityModifier),
			"valid":            x.Valid,
		}
	case pgtype.Interval:
		return map[string]any{
			"microseconds": x.Microseconds,
			"days":         int64(x.Days),
			"months":       int64(x.Months),
			"valid":        x.Valid,
		}
	case pgtype.Time:
		return map[string]any{
			"microseconds": x.Microseconds,
			"valid":        x.Valid,
		}
	case pgtype.Bits:
		return map[string]any{
			"bytes": base64.StdEncoding.EncodeToString(x.Bytes),
			"len":   int64(x.Len),
			"valid": x.Valid,
		}
	case pgtype.Point:
		return map[string]any{
			jsonPgTypeKey: jsonPgTypePoint,
			"p":           vec2ToJSON(x.P),
			"valid":       x.Valid,
		}
	case pgtype.Line:
		return map[string]any{
			"a":     floatToJSON(x.A),
			"b":     floatToJSON(x.B),
			"c":     floatToJSON(x.C),
			"valid": x.Valid,
		}
	case pgtype.Lseg:
		return map[string]any{
			jsonPgTypeKey: jsonPgTypeLseg,
			"p":           vec2SeqToJSON(x.P[:]),
			"valid":       x.Valid,
		}
	case pgtype.Box:
		return map[string]any{
			jsonPgTypeKey: jsonPgTypeBox,
			"p":           vec2SeqToJSON(x.P[:]),
			"valid":       x.Valid,
		}
	case pgtype.Path:
		return map[string]any{
			"p":      vec2SeqToJSON(x.P),
			"closed": x.Closed,
			"valid":  x.Valid,
		}
	case pgtype.Polygon:
		return map[string]any{
			jsonPgTypeKey: jsonPgTypePolygon,
			"p":           vec2SeqToJSON(x.P),
			"valid":       x.Valid,
		}
	case pgtype.Circle:
		return map[string]any{
			"p":     vec2ToJSON(x.P),
			"r":     floatToJSON(x.R),
			"valid": x.Valid,
		}
	case pgtype.TID:
		return map[string]any{
			"blocknumber":  int64(x.BlockNumber),
			"offsetnumber": int64(x.OffsetNumber),
			"valid":        x.Valid,
		}
	case pgtype.TSVector:
		lex := make([]map[string]any, 0, len(x.Lexemes))
		for _, l := range x.Lexemes {
			pos := make([]map[string]any, 0, len(l.Positions))
			for _, p := range l.Positions {
				pos = append(pos, map[string]any{
					"position": int64(p.Position),
					"weight":   int64(p.Weight),
				})
			}
			lex = append(lex, map[string]any{
				"word":      l.Word,
				"positions": pos,
			})
		}
		return map[string]any{
			"lexemes": lex,
			"valid":   x.Valid,
		}
	case pgtype.Hstore:
		// Hstore keys are open-set so the canonical-key probe can't
		// distinguish it from a generic JSON object. Wrap with the
		// discriminator and preserve the `*string` nil-vs-empty
		// distinction (nil → JSON null, "" → JSON empty string).
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		inner := make(map[string]any, len(keys))
		for _, k := range keys {
			val := x[k]
			if val == nil {
				inner[k] = nil
			} else {
				inner[k] = *val
			}
		}
		return map[string]any{
			jsonPgTypeKey: jsonPgTypeHstore,
			"values":      inner,
		}
	case pgtype.Range[any]:
		return map[string]any{
			"lower":     cellValueToJSON(x.Lower),
			"upper":     cellValueToJSON(x.Upper),
			"lowertype": int64(x.LowerType),
			"uppertype": int64(x.UpperType),
			"valid":     x.Valid,
		}
	case pgtype.Multirange[pgtype.Range[any]]:
		// Bare JSON arrays can't be distinguished from generic []any
		// cells, so the multirange carries the same `$pgtype`
		// discriminator wrapper as Hstore.
		ranges := make([]any, 0, len(x))
		for _, r := range x {
			ranges = append(ranges, cellValueToJSON(r))
		}
		return map[string]any{
			jsonPgTypeKey: jsonPgTypeMultirange,
			"values":      ranges,
		}
	case netip.Prefix:
		return map[string]any{"prefix": x.String()}
	case net.HardwareAddr:
		// Macaddr nests the binary discriminator so the bytes round-
		// trip via the same $pgtype:binary envelope as a top-level
		// []byte cell. Keeps decode logic symmetric.
		return map[string]any{
			"macaddr": map[string]any{
				jsonPgTypeKey: jsonPgTypeBinary,
				"data":        base64.StdEncoding.EncodeToString(x),
			},
		}
	case PostgresV3CellRaw:
		return map[string]any{
			"format": int64(x.Format),
			"bytes":  base64.StdEncoding.EncodeToString(x.Bytes),
		}
	case [16]uint8:
		// A uuid as pgx scans a uuid[] element, nests the binary
		// discriminator as macaddr does; reflection would write its 16
		// bytes as numbers that read back as a []any no codec encodes.
		return map[string]any{
			"uuid": map[string]any{
				jsonPgTypeKey: jsonPgTypeBinary,
				"data":        base64.StdEncoding.EncodeToString(x[:]),
			},
		}
	case float64:
		return floatToJSON(x)
	case float32:
		return floatToJSON(float64(x))
	case []any:
		// An array cell whose elements (at any depth) include one JSON
		// has no value for (a timestamptz[]'s time.Time, a numeric[]'s
		// pgtype.Numeric, a float8[]'s NaN): written in the $pgtype:
		// array wrapper, each element as a cell of its type is, which
		// arrayFromJSON reads back as those values. Written as the
		// element objects encoding/json gives, they came back as text, a
		// float or an object of Go field names, which no codec encodes
		// back for the client, and a NaN or an infinity failed the write.
		if jsonTypedElems(x) {
			return map[string]any{jsonPgTypeKey: jsonPgTypeArray, jsonArrayElements: arrayElemsToJSON(x)}
		}
		return jsonBinaryElems(v)
	case map[string]any:
		// An array of other dimensions or lower bounds than one from 1,
		// or a record (the codec's maps, as the recorder decodes them),
		// holding a value JSON has no value for: written in the $pgtype:
		// array or record wrapper, as a []any of such elements is.
		if w, ok := typedMapToJSON(x); ok {
			return w
		}
		// An array cell (bytea[], a multi-dim array), a record, or a
		// json/jsonb document: written as before, but for a []byte element
		// or value at any depth, which encoding/json would write as a bare
		// base64 string that reads back as text. Such an element is
		// written in the $pgtype: binary wrapper, as a []byte cell is, and
		// recoverCellFromJSON reads it back as bytes.
		return jsonBinaryElems(v)
	}
	// Default: emit value as-is. Numbers, strings, bools, generic
	// jsonb-shaped maps/slices all flow through encoding/json's
	// reflective path correctly.
	return v
}

// jsonBinaryElems is v, an array, record or document cell's value, with
// each []byte in it at any depth replaced by its $pgtype: binary wrapper,
// each [16]uint8, net.HardwareAddr and pgtype.Bits by the object a cell of
// its type is written as (cellValueToJSON), each -0 and whole float from
// 2^63 by the number floatToJSON writes, and everything else as it is: a
// container that holds none of them is itself.
func jsonBinaryElems(v any) any {
	if !jsonNeedsElems(v) {
		return v
	}
	switch x := v.(type) {
	case []byte, [16]uint8, net.HardwareAddr, pgtype.Bits:
		return cellValueToJSON(x)
	case float64:
		return floatToJSON(x)
	case float32:
		return floatToJSON(float64(x))
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsonBinaryElems(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = jsonBinaryElems(e)
		}
		return out
	}
	return v
}

// jsonNeedsElems reports whether v holds, at any depth, a value
// jsonBinaryElems writes otherwise than encoding/json does (holdsBytes, or
// a float jsonFloatAsNumber reports).
func jsonNeedsElems(v any) bool {
	switch x := v.(type) {
	case []byte, [16]uint8, net.HardwareAddr, pgtype.Bits:
		return true
	case float64:
		return jsonFloatAsNumber(x)
	case float32:
		return jsonFloatAsNumber(float64(x))
	case []any:
		for _, e := range x {
			if jsonNeedsElems(e) {
				return true
			}
		}
	case map[string]any:
		for _, e := range x {
			if jsonNeedsElems(e) {
				return true
			}
		}
	}
	return false
}

// jsonTypedElems reports whether x, an array cell's elements or a record's
// fields, holds at any depth of its nested arrays and records a value of a
// type pgx scans an element to that JSON has no value for: a time, a
// pgtype struct other than a bit string, or a non-finite float. An inet
// is not one: encoding/json writes it as its text, which a released
// keploy replays, and which the load reads back as the inet by its
// column's type (pgTypedValue).
func jsonTypedElems(x []any) bool {
	for _, e := range x {
		switch y := e.(type) {
		case []any:
			if jsonTypedElems(y) {
				return true
			}
		case map[string]any:
			if typedMapNeedsWrap(y) {
				return true
			}
		case time.Time, pgtype.Numeric, pgtype.Interval, pgtype.Time,
			pgtype.Point, pgtype.Line, pgtype.Lseg, pgtype.Box, pgtype.Path,
			pgtype.Polygon, pgtype.Circle, pgtype.TID, pgtype.TSVector,
			pgtype.Hstore, pgtype.Range[any], pgtype.Multirange[pgtype.Range[any]]:
			return true
		case float64:
			if jsonWrapsFloat(y) {
				return true
			}
		case float32:
			if jsonWrapsFloat(float64(y)) {
				return true
			}
		}
	}
	return false
}

// The keys of the codec's array and record maps (integrations'
// pkg/postgres/v3/codec): an array of other dimensions or lower bounds
// than one from 1 is {"dims", "lower_bounds", "elements"[,
// "null_bitmap": true]}, a binary record {"oids", "fields"}.
const (
	jsonArrayDims        = "dims"
	jsonArrayLowerBounds = "lower_bounds"
	jsonArrayElements    = "elements"
	jsonArrayNullBitmap  = "null_bitmap"
	jsonRecordOIDs       = "oids"
	jsonRecordFields     = "fields"
)

// typedMapToJSON is m, the codec's array or record map, in the $pgtype:
// array or record wrapper, and ok, when its elements or fields hold a
// value JSON has no value for (jsonTypedElems) or a bit string, whose
// object a plain map's elements read back as a document's
// (jsonDocumentFromJSON). A 1-D array of bit strings is not wrapped: its
// list reads them back (recoverJSONArray), as a released keploy does.
// Its dimensions, lower bounds and field types are integers, as they are.
// A map of any other keys (a json/jsonb document, which holds no such
// value), or one holding no such value, is not ok: it is written as
// before.
func typedMapToJSON(m map[string]any) (map[string]any, bool) {
	if !typedMapNeedsWrap(m) {
		return nil, false
	}
	switch {
	case isJSONArrayMap(m):
		elems := m[jsonArrayElements].([]any)
		w := map[string]any{
			jsonPgTypeKey:        jsonPgTypeArray,
			jsonArrayDims:        m[jsonArrayDims],
			jsonArrayLowerBounds: m[jsonArrayLowerBounds],
			jsonArrayElements:    arrayElemsToJSON(elems),
		}
		if _, ok := m[jsonArrayNullBitmap]; ok {
			w[jsonArrayNullBitmap] = true
		}
		return w, true
	case isJSONRecordMap(m):
		fields := m[jsonRecordFields].([]any)
		out := make([]any, len(fields))
		for i, f := range fields {
			out[i] = cellValueToJSON(f)
		}
		return map[string]any{
			jsonPgTypeKey:    jsonPgTypeRecord,
			jsonRecordOIDs:   m[jsonRecordOIDs],
			jsonRecordFields: out,
		}, true
	}
	return nil, false
}

// typedMapNeedsWrap reports whether m is the codec's array or record map
// whose elements or fields hold a value JSON has no value for
// (jsonTypedElems) or a bit string: typedMapToJSON's wrap, without
// building it.
func typedMapNeedsWrap(m map[string]any) bool {
	var x []any
	switch {
	case isJSONArrayMap(m):
		x = m[jsonArrayElements].([]any)
	case isJSONRecordMap(m):
		x = m[jsonRecordFields].([]any)
	default:
		return false
	}
	return jsonTypedElems(x) || jsonHoldsBits(x)
}

// jsonHoldsBits reports whether x, an array's elements or a record's
// fields, holds a pgtype.Bits, itself or in a nested array. (One in a
// nested record map makes jsonTypedElems true.)
func jsonHoldsBits(x []any) bool {
	for _, e := range x {
		switch y := e.(type) {
		case pgtype.Bits:
			return true
		case []any:
			if jsonHoldsBits(y) {
				return true
			}
		}
	}
	return false
}

// isJSONArrayMap reports whether m has the codec's array map's keys and
// kinds: dims, lower_bounds and elements lists, dims and lower_bounds of
// integers, and a null_bitmap of true if any.
func isJSONArrayMap(m map[string]any) bool {
	switch len(m) {
	case 3:
	case 4:
		if b, ok := m[jsonArrayNullBitmap].(bool); !ok || !b {
			return false
		}
	default:
		return false
	}
	dims, ok1 := m[jsonArrayDims].([]any)
	lbs, ok2 := m[jsonArrayLowerBounds].([]any)
	_, ok3 := m[jsonArrayElements].([]any)
	return ok1 && ok2 && ok3 && jsonInts(dims) && jsonInts(lbs)
}

// isJSONRecordMap reports whether m has the codec's record map's keys and
// kinds: an oids list of integers and a fields list as long.
func isJSONRecordMap(m map[string]any) bool {
	if len(m) != 2 {
		return false
	}
	oids, ok1 := m[jsonRecordOIDs].([]any)
	fields, ok2 := m[jsonRecordFields].([]any)
	return ok1 && ok2 && len(oids) == len(fields) && jsonInts(oids)
}

// jsonInts reports whether each of x is an integer of a Go type the codec
// holds one as.
func jsonInts(x []any) bool {
	for _, e := range x {
		switch e.(type) {
		case int, int32, int64, uint32:
		default:
			return false
		}
	}
	return true
}

// jsonWrapsFloat reports whether f is written in the $pgtype: float
// wrapper (floatToJSON): JSON has no NaN or infinity.
func jsonWrapsFloat(f float64) bool {
	return math.IsNaN(f) || math.IsInf(f, 0)
}

// jsonFloatAsNumber reports whether f is written as a JSON number other
// than encoding/json writes it (floatToJSON): a -0, or a whole float from
// 2^63.
func jsonFloatAsNumber(f float64) bool {
	return (f == 0 && math.Signbit(f)) || f >= 1<<63
}

// arrayElemsToJSON is x, an array cell's elements, with each element
// written as a cell of its type is (cellValueToJSON) and each nested array
// as a list of its own elements so written.
func arrayElemsToJSON(x []any) []any {
	out := make([]any, len(x))
	for i, e := range x {
		if sub, ok := e.([]any); ok {
			out[i] = arrayElemsToJSON(sub)
			continue
		}
		out[i] = cellValueToJSON(e)
	}
	return out
}

// arrayFromJSON is the array cell a $pgtype: array wrapper holds: each
// element read back as a cell is (recoverCellFromJSON), each nested list
// as a nested array.
func arrayFromJSON(m map[string]any) (any, error) {
	elems, ok := m[jsonArrayElements].([]any)
	if !ok {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype array: elements must be a list, got %T", m[jsonArrayElements])
	}
	out, err := arrayElemsFromJSON(elems)
	if err != nil {
		return nil, err
	}
	if len(m) == 2 {
		return out, nil
	}
	// The codec's array map: its dimensions and lower bounds, and its
	// null_bitmap flag. Its elements are flat: a nested list is no
	// element of it.
	for i, e := range elems {
		if _, sub := e.([]any); sub {
			return nil, fmt.Errorf("PostgresV3Cell: $pgtype array: element %d is a list; the elements of an array with dims are flat", i)
		}
	}
	want := 4
	if _, ok := m[jsonArrayNullBitmap]; ok {
		if b, isBool := m[jsonArrayNullBitmap].(bool); !isBool || !b {
			return nil, fmt.Errorf("PostgresV3Cell: $pgtype array: null_bitmap must be true, got %v", m[jsonArrayNullBitmap])
		}
		want = 5
	}
	if len(m) != want {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype array: want elements, dims, lower_bounds and an optional null_bitmap")
	}
	dims, err := jsonIntList(m[jsonArrayDims])
	if err != nil {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype array dims: %w", err)
	}
	lbs, err := jsonIntList(m[jsonArrayLowerBounds])
	if err != nil {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype array lower_bounds: %w", err)
	}
	if err := checkJSONArrayShape(dims, lbs, len(out)); err != nil {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype array: %w", err)
	}
	a := map[string]any{jsonArrayDims: dims, jsonArrayLowerBounds: lbs, jsonArrayElements: out}
	if want == 5 {
		a[jsonArrayNullBitmap] = true
	}
	return a, nil
}

// jsonMaxArrayDims is Postgres's MAXDIM: an array has at most 6
// dimensions.
const jsonMaxArrayDims = 6

// checkJSONArrayShape is an error unless dims and lbs are the codec's
// array map's (shapedArray in integrations' pkg/postgres/v3/codec): 1 to
// 6 dimensions, a lower bound for each, each length at least 1, each
// lower bound plus length an int4 (ArrayCheckBounds), and as many elements
// as the lengths' product.
func checkJSONArrayShape(dims, lbs []any, n int) error {
	if len(dims) == 0 || len(dims) > jsonMaxArrayDims {
		return fmt.Errorf("want 1 to %d dims, got %d", jsonMaxArrayDims, len(dims))
	}
	if len(lbs) != len(dims) {
		return fmt.Errorf("want %d lower_bounds, got %d", len(dims), len(lbs))
	}
	total := int64(1)
	for i := range dims {
		length, lb := dims[i].(int64), lbs[i].(int64)
		if length < 1 || length > math.MaxInt32 {
			return fmt.Errorf("dims[%d]: want a length from 1 to %d, got %d", i, math.MaxInt32, length)
		}
		if lb < math.MinInt32 || lb > math.MaxInt32-length {
			return fmt.Errorf("lower_bounds[%d]: %d plus length %d is outside int4", i, lb, length)
		}
		if total *= length; total > int64(n) {
			return fmt.Errorf("dims %v want more than the %d elements", dims, n)
		}
	}
	if total != int64(n) {
		return fmt.Errorf("dims %v want %d elements, got %d", dims, total, n)
	}
	return nil
}

// recordFromJSON is the record cell a $pgtype: record wrapper holds: its
// field types, and each field read back as a cell is.
func recordFromJSON(m map[string]any) (any, error) {
	if len(m) != 3 {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype record: want only its oids and fields")
	}
	oids, err := jsonIntList(m[jsonRecordOIDs])
	if err != nil {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype record oids: %w", err)
	}
	for i, o := range oids {
		if n := o.(int64); n < 0 || n > math.MaxUint32 {
			return nil, fmt.Errorf("PostgresV3Cell: $pgtype record oids[%d]: %d is not a type OID", i, n)
		}
	}
	fields, ok := m[jsonRecordFields].([]any)
	if !ok || len(fields) != len(oids) {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype record: want a list of %d fields, got %T", len(oids), m[jsonRecordFields])
	}
	out := make([]any, len(fields))
	for i, f := range fields {
		r, err := recoverCellFromJSON(f)
		if err != nil {
			return nil, fmt.Errorf("PostgresV3Cell: record field %d: %w", i, err)
		}
		out[i] = r
	}
	return map[string]any{jsonRecordOIDs: oids, jsonRecordFields: out}, nil
}

// jsonIntList is v, a JSON list of integers, as a list of int64.
func jsonIntList(v any) ([]any, error) {
	x, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("want a list, got %T", v)
	}
	out := make([]any, len(x))
	for i, e := range x {
		n, ok := e.(json.Number)
		if !ok {
			return nil, fmt.Errorf("[%d]: want an integer, got %T", i, e)
		}
		k, err := n.Int64()
		if err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		out[i] = k
	}
	return out, nil
}

func arrayElemsFromJSON(x []any) ([]any, error) {
	out := make([]any, len(x))
	for i, e := range x {
		var (
			r   any
			err error
		)
		if sub, ok := e.([]any); ok {
			r, err = arrayElemsFromJSON(sub)
		} else {
			r, err = recoverCellFromJSON(e)
		}
		if err != nil {
			return nil, fmt.Errorf("PostgresV3Cell: array[%d]: %w", i, err)
		}
		out[i] = r
	}
	return out, nil
}

func vec2ToJSON(v pgtype.Vec2) map[string]any {
	return map[string]any{"x": floatToJSON(v.X), "y": floatToJSON(v.Y)}
}

func vec2SeqToJSON(ps []pgtype.Vec2) []any {
	out := make([]any, 0, len(ps))
	for _, p := range ps {
		out = append(out, vec2ToJSON(p))
	}
	return out
}

// floatToJSON returns a json.Marshal-safe Go value for f. Finite floats
// emit as bare JSON numbers, f itself but for two that encoding/json
// writes as an integer, which read back as another value: a -0 (written
// -0, read back as the integer 0) is written -0.0, and a whole float from
// 2^63 (written in all its digits, read back as a uint64) in exponent
// form; any keploy reads either back as the float. NaN / ±Inf are wrapped
// in the `$pgtype: float` envelope (encoding/json rejects them with
// "unsupported value: NaN" / "+Inf" / "-Inf" otherwise, which would abort
// the whole InsertMock call). Decode side: decodeJSONFloat.
//
// The wrapped string uses the same tokens math.NaN() and strconv print —
// "NaN", "+Inf", "-Inf" — so it round-trips through strconv.ParseFloat
// without bespoke parsing.
func floatToJSON(f float64) any {
	switch {
	case math.IsNaN(f):
		return map[string]any{jsonPgTypeKey: jsonPgTypeFloat, "value": "NaN"}
	case math.IsInf(f, 1):
		return map[string]any{jsonPgTypeKey: jsonPgTypeFloat, "value": "+Inf"}
	case math.IsInf(f, -1):
		return map[string]any{jsonPgTypeKey: jsonPgTypeFloat, "value": "-Inf"}
	case f == 0 && math.Signbit(f):
		// encoding/json writes -0, which reads back as the integer 0.
		return json.Number("-0.0")
	case f >= 1<<63:
		// encoding/json writes a whole float from 2^63 (1e19) in all its
		// digits, which reads back as a uint64 (an xid8's): in exponent
		// form it reads back as the float.
		return json.Number(strconv.FormatFloat(f, 'e', -1, 64))
	}
	return f
}

// UnmarshalJSON parses the JSON form back into the cell's logical
// Go-typed Value. Mirrors UnmarshalYAML's type-recovery shape: scalars
// map directly, mappings dispatch via the canonical-key-set probe (or
// the `$pgtype` discriminator for ambiguous shapes), arrays come back
// as []any with each element recursively recovered.
func (c *PostgresV3Cell) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("PostgresV3Cell: decode JSON: %w", err)
	}
	v, err := recoverCellFromJSON(raw)
	if err != nil {
		return err
	}
	c.Value = v
	return nil
}

// recoverCellFromJSON walks a parsed JSON value and reconstructs the
// Go-typed cell value.
func recoverCellFromJSON(raw any) (any, error) {
	switch x := raw.(type) {
	case nil:
		return nil, nil
	case bool:
		return x, nil
	case json.Number:
		// Prefer int64 — yaml.v3 widens every !!int to int64 through
		// the untyped decode path, so the JSON path matches that
		// width to keep cohort matching's type-switch consistent.
		// An integer past int64 (an xid8 from 2^63) is a uint64, as
		// yaml.v3 reads it. Fall through to float64 only if the literal
		// carries a fraction or overflows uint64.
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
		if u, err := strconv.ParseUint(string(x), 10, 64); err == nil {
			return u, nil
		}
		f, err := x.Float64()
		if err != nil {
			return nil, fmt.Errorf("PostgresV3Cell: invalid number %q: %w", string(x), err)
		}
		return f, nil
	case string:
		if x == legacyNullSentinel {
			return nil, nil
		}
		return x, nil
	case []any:
		return recoverJSONArray(x)
	case map[string]any:
		return recoverPgMappingFromJSON(x)
	}
	return nil, fmt.Errorf("PostgresV3Cell: unexpected JSON type %T", raw)
}

// recoverJSONArray is x, an array cell (a pgtype array, a multi-dim one, a
// record, or a json/jsonb array), read back element by element. The
// encoder writes an element as a value JSON carries, or, for one it cannot
// (jsonBinaryElems), as a []byte's, a uuid's or a macaddr's binary wrapper
// or a bit string's object; an array holding any other pgtype shape (a
// range, a numeric, an interval, a time) is written in the $pgtype: array
// wrapper (arrayFromJSON) and does not reach here, but an inet[], whose
// elements encoding/json writes as their texts, and an older mock's do. So
// an element object is read as a document's (recoverJSONDocumentValue),
// which takes the three wrappers, but for exactly a bit string's object;
// a {"prefix": "10.0.0.0/8"} in a jsonb array is the application's.
func recoverJSONArray(x []any) ([]any, error) {
	out := make([]any, len(x))
	for i, e := range x {
		var (
			r   any
			err error
		)
		switch y := e.(type) {
		case []any:
			r, err = recoverJSONArray(y)
		case map[string]any:
			if isJSONBitsElement(y) {
				r, err = bitsFromJSON(y)
			} else {
				r, err = recoverJSONDocumentValue(y)
			}
		default:
			r, err = recoverCellFromJSON(e)
		}
		if err != nil {
			return nil, fmt.Errorf("PostgresV3Cell: array[%d]: %w", i, err)
		}
		out[i] = r
	}
	return out, nil
}

// isJSONBitsElement reports whether m is exactly the object the encoder
// writes for a pgtype.Bits element: its bytes as base64 text, its length
// an integer, and valid a bool.
func isJSONBitsElement(m map[string]any) bool {
	if len(m) != 3 {
		return false
	}
	s, ok := m["bytes"].(string)
	if !ok {
		return false
	}
	if _, err := base64.StdEncoding.DecodeString(s); err != nil {
		return false
	}
	if _, ok := m["valid"].(bool); !ok {
		return false
	}
	n, ok := m["len"].(json.Number)
	if !ok {
		return false
	}
	_, err := n.Int64()
	return err == nil
}

// recoverPgMappingFromJSON probes a parsed JSON object for the
// `$pgtype` discriminator first (ambiguous shapes), then falls through
// to canonical-key-set probing for unambiguous shapes. Unknown shapes
// pass through as a generic map[string]any so jsonb-shaped payloads
// keep their structure.
//
// An object is taken for a shape only when its values are of the kinds
// the encoder writes for it, as an application's document can have any
// shape's keys: a {"prefix": "img_"}, a {"macaddr": "08:00:2b:01:02:03"},
// a {"format": "png", "bytes": 2048}, a {"$pgtype": "x"}, a {"bytes":
// 2048, "len": 1, "valid": true} or a {"microseconds": "x", "valid": "y"}
// is a document (jsonDocumentFromJSON), where it used to fail the mock's
// load. A value of the right kind that the shape's decoder rejects (an
// out-of-range field) still fails it.
func recoverPgMappingFromJSON(m map[string]any) (any, error) {
	if v, ok, err := pgShapeFromJSON(m); ok {
		return v, err
	}
	return jsonDocumentFromJSON(m)
}

// pgShapeFromJSON is the value m holds when it is a pgtype shape's object
// (ok), or the error that shape's decoder gives its values.
func pgShapeFromJSON(m map[string]any) (v any, ok bool, err error) {
	if disc, isDisc := m[jsonPgTypeKey].(string); isDisc {
		v, err = decodeJSONByDiscriminator(disc, m)
		if errors.Is(err, errUnknownJSONPgType) {
			return nil, false, nil
		}
		return v, true, err
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	switch {
	case len(keys) == 1 && keys[0] == "prefix" && isJSONPrefix(m["prefix"]):
		v, err = decodeJSONPrefix(m["prefix"])
	case len(keys) == 1 && keys[0] == "macaddr" && isJSONBinaryWrapper(m["macaddr"]):
		v, err = decodeJSONHWAddr(m["macaddr"])
	case len(keys) == 1 && keys[0] == "uuid" && isJSONUUIDBytes(m["uuid"]):
		v, err = decodeJSONUUIDBytes(m["uuid"])
	case keysEq(keys, []string{"exp", "infinitymodifier", "int", "nan", "valid"}) && jsonFieldsAre(m, jsonNumericFields):
		v, err = numericFromJSON(m)
	case keysEq(keys, []string{"days", "microseconds", "months", "valid"}) && jsonFieldsAre(m, jsonIntervalFields):
		v, err = intervalFromJSON(m)
	case keysEq(keys, []string{"microseconds", "valid"}) && jsonFieldsAre(m, jsonTimeFields):
		v, err = timeFromJSON(m)
	case keysEq(keys, []string{"bytes", "len", "valid"}) && jsonFieldsAre(m, jsonBitsFields):
		v, err = bitsFromJSON(m)
	case keysEq(keys, []string{"a", "b", "c", "valid"}) && jsonFieldsAre(m, jsonLineFields):
		v, err = lineFromJSON(m)
	case keysEq(keys, []string{"closed", "p", "valid"}) && jsonFieldsAre(m, jsonPathFields):
		v, err = pathFromJSON(m)
	case keysEq(keys, []string{"p", "r", "valid"}) && jsonFieldsAre(m, jsonCircleFields):
		v, err = circleFromJSON(m)
	case keysEq(keys, []string{"blocknumber", "offsetnumber", "valid"}) && jsonFieldsAre(m, jsonTIDFields):
		v, err = tidFromJSON(m)
	case keysEq(keys, []string{"lexemes", "valid"}) && jsonFieldsAre(m, jsonTSVectorFields):
		v, err = tsvectorFromJSON(m)
	case keysEq(keys, []string{"lower", "lowertype", "upper", "uppertype", "valid"}) && jsonFieldsAre(m, jsonRangeFields):
		v, err = rangeFromJSON(m)
	case keysEq(keys, []string{"bytes", "format"}) && isJSONRawCell(m):
		v, err = rawCellFromJSON(m)
	default:
		return nil, false, nil
	}
	return v, true, err
}

// jsonKind is a set of the kinds of JSON value a pgtype shape's field is
// written as, for pgShapeFromJSON's jsonFieldsAre.
type jsonKind uint8

const (
	jsonNum jsonKind = 1 << iota
	jsonBool
	jsonStr
	jsonNull
	jsonArr
	jsonObj
	jsonAny = jsonNum | jsonBool | jsonStr | jsonNull | jsonArr | jsonObj
	// jsonFloat is floatToJSON's: a number, or the $pgtype: float wrapper
	// of a non-finite one.
	jsonFloat = jsonNum | jsonObj
)

// The kinds each shape's encoder (cellValueToJSON) writes its fields as,
// a bit string's bytes also an array of ints as bitsFromJSON reads one.
var (
	jsonNumericFields  = map[string]jsonKind{"int": jsonStr, "exp": jsonNum, "nan": jsonBool, "infinitymodifier": jsonNum, "valid": jsonBool}
	jsonIntervalFields = map[string]jsonKind{"microseconds": jsonNum, "days": jsonNum, "months": jsonNum, "valid": jsonBool}
	jsonTimeFields     = map[string]jsonKind{"microseconds": jsonNum, "valid": jsonBool}
	jsonBitsFields     = map[string]jsonKind{"bytes": jsonStr | jsonArr, "len": jsonNum, "valid": jsonBool}
	jsonLineFields     = map[string]jsonKind{"a": jsonFloat, "b": jsonFloat, "c": jsonFloat, "valid": jsonBool}
	jsonPathFields     = map[string]jsonKind{"p": jsonArr, "closed": jsonBool, "valid": jsonBool}
	jsonCircleFields   = map[string]jsonKind{"p": jsonObj, "r": jsonFloat, "valid": jsonBool}
	jsonTIDFields      = map[string]jsonKind{"blocknumber": jsonNum, "offsetnumber": jsonNum, "valid": jsonBool}
	jsonTSVectorFields = map[string]jsonKind{"lexemes": jsonArr, "valid": jsonBool}
	jsonRangeFields    = map[string]jsonKind{"lower": jsonAny, "upper": jsonAny, "lowertype": jsonNum, "uppertype": jsonNum, "valid": jsonBool}
)

// jsonFieldsAre reports whether each field of m that kinds names holds a
// value of one of its kinds.
func jsonFieldsAre(m map[string]any, kinds map[string]jsonKind) bool {
	for k, want := range kinds {
		v, ok := m[k]
		if !ok || want&jsonKindOf(v) == 0 {
			return false
		}
	}
	return true
}

// jsonKindOf is the kind of v, a parsed JSON value (or a Go fixture's).
func jsonKindOf(v any) jsonKind {
	switch v.(type) {
	case nil:
		return jsonNull
	case json.Number, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return jsonNum
	case bool:
		return jsonBool
	case string:
		return jsonStr
	case []any:
		return jsonArr
	case map[string]any:
		return jsonObj
	}
	return 0
}

// jsonDocumentFromJSON is m, a generic JSON object (a jsonb top-level
// value, an ad-hoc map), read back as a document: each value through
// recoverJSONDocumentValue. Walking the values converts nested numbers
// from json.Number to int64/float64 — without this, downstream gob
// transport (PostgresV3Cell.GobEncode) errors out on the json.Number type
// with `unsupported Value type json.Number` for any jsonb cell that
// contains an integer leaf.
func jsonDocumentFromJSON(m map[string]any) (any, error) {
	out := make(map[string]any, len(m))
	for k, v := range m {
		r, err := recoverJSONDocumentValue(v)
		if err != nil {
			return nil, fmt.Errorf("jsonb[%q]: %w", k, err)
		}
		out[k] = r
	}
	return out, nil
}

// recoverJSONDocumentValue is raw, a value inside a document
// (jsonDocumentFromJSON), read back as the document's own. A document's
// content is the application's, so an object in it is the application's
// object whatever its keys ({"prefix": "10.0.0.0/8"} is not a
// netip.Prefix, a {"$pgtype": "timestamp", ...} not a time.Time), but for
// the three objects the encoder writes in a document in place of a value
// JSON cannot carry (jsonBinaryElems): the $pgtype: binary wrapper of a
// []byte, a {"uuid": wrapper} of 16 bytes and a {"macaddr": wrapper},
// each exactly as written. A bit string's object, whose bytes are bare
// base64, is not told apart from an application's: pgx scans a json or
// jsonb value into JSON's own types, so a document never holds one.
// Scalars read as they do anywhere (recoverCellFromJSON).
func recoverJSONDocumentValue(raw any) (any, error) {
	switch x := raw.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			r, err := recoverJSONDocumentValue(e)
			if err != nil {
				return nil, fmt.Errorf("PostgresV3Cell: array[%d]: %w", i, err)
			}
			out[i] = r
		}
		return out, nil
	case map[string]any:
		if b, ok := jsonBinaryWrapper(x); ok {
			return b, nil
		}
		if len(x) == 1 {
			if w, ok := x["uuid"]; ok && isJSONUUIDBytes(w) {
				return decodeJSONUUIDBytes(w)
			}
			if w, ok := x["macaddr"].(map[string]any); ok {
				if b, ok := jsonBinaryWrapper(w); ok {
					return net.HardwareAddr(b), nil
				}
			}
		}
		return jsonDocumentFromJSON(x)
	}
	return recoverCellFromJSON(raw)
}

// isJSONBinaryWrapper reports whether v is exactly a $pgtype: binary
// wrapper (jsonBinaryWrapper).
func isJSONBinaryWrapper(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	_, ok = jsonBinaryWrapper(m)
	return ok
}

// isJSONPrefix reports whether v is a netip.Prefix cell's text, as the
// encoder writes it in {"prefix": v}.
func isJSONPrefix(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	_, err := netip.ParsePrefix(s)
	return err == nil
}

// isJSONRawCell reports whether m, an object with the keys "bytes" and
// "format", holds what the encoder writes for a PostgresV3CellRaw: its
// bytes as base64 text and its format as an integer (whose range
// rawCellFromJSON checks).
func isJSONRawCell(m map[string]any) bool {
	s, ok := m["bytes"].(string)
	if !ok {
		return false
	}
	if _, err := base64.StdEncoding.DecodeString(s); err != nil {
		return false
	}
	n, ok := m["format"].(json.Number)
	if !ok {
		return false
	}
	_, err := n.Int64()
	return err == nil
}

// jsonBinaryWrapper is the bytes m holds when it is exactly a $pgtype:
// binary wrapper, {"$pgtype": "binary", "data": <base64>}.
func jsonBinaryWrapper(m map[string]any) ([]byte, bool) {
	if len(m) != 2 || m[jsonPgTypeKey] != jsonPgTypeBinary {
		return nil, false
	}
	data, ok := m["data"].(string)
	if !ok {
		return nil, false
	}
	b, err := base64.StdEncoding.DecodeString(data)
	return b, err == nil
}

func decodeJSONByDiscriminator(disc string, m map[string]any) (any, error) {
	switch disc {
	case jsonPgTypeBinary:
		return decodeJSONBinary(m["data"])
	case jsonPgTypeTimestamp:
		return decodeJSONTimestamp(m["value"])
	case jsonPgTypePoint:
		return pointFromJSON(m)
	case jsonPgTypeLseg:
		return lsegFromJSON(m)
	case jsonPgTypeBox:
		return boxFromJSON(m)
	case jsonPgTypePolygon:
		return polygonFromJSON(m)
	case jsonPgTypeHstore:
		return hstoreFromJSON(m)
	case jsonPgTypeMultirange:
		return multirangeFromJSON(m)
	case jsonPgTypeFloat:
		return decodeJSONFloat(m["value"])
	case jsonPgTypeArray:
		if !jsonKeysAre(m, jsonArrayElements) && !jsonKeysAre(m, jsonArrayElements, jsonArrayDims, jsonArrayLowerBounds) &&
			!jsonKeysAre(m, jsonArrayElements, jsonArrayDims, jsonArrayLowerBounds, jsonArrayNullBitmap) {
			break
		}
		return arrayFromJSON(m)
	case jsonPgTypeRecord:
		if !jsonKeysAre(m, jsonRecordOIDs, jsonRecordFields) {
			break
		}
		return recordFromJSON(m)
	}
	return nil, fmt.Errorf("PostgresV3Cell: %w %q", errUnknownJSONPgType, disc)
}

// jsonKeysAre reports whether m's keys are exactly "$pgtype" and keys: an
// array or record wrapper's. An object of other keys with such a $pgtype
// (an older mock's document) is a document, as before the wrappers.
func jsonKeysAre(m map[string]any, keys ...string) bool {
	if len(m) != len(keys)+1 {
		return false
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}

// errUnknownJSONPgType is decodeJSONByDiscriminator's error for a
// "$pgtype" value no encoder writes: the object is a document's.
var errUnknownJSONPgType = errors.New("unknown $pgtype")

// decodeJSONFloat parses the string token produced by floatToJSON back
// into a float64. The encoder only emits this wrapper for non-finite
// values, so a finite literal here is a hand-edited mock or a future
// extension — accept anything strconv accepts to stay forward-compatible.
func decodeJSONFloat(v any) (any, error) {
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype:float value must be a string, got %T", v)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil, fmt.Errorf("PostgresV3Cell: $pgtype:float invalid value %q: %w", s, err)
	}
	return f, nil
}

func keysEq(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	for i := range g {
		if g[i] != w[i] {
			return false
		}
	}
	return true
}

// ===== Per-pgtype JSON reconstructors =====

func numericFromJSON(m map[string]any) (pgtype.Numeric, error) {
	out := pgtype.Numeric{}
	if v, ok := m["int"]; ok && v != nil {
		s, err := asString(v)
		if err != nil {
			return out, fmt.Errorf("pg/numeric int: %w", err)
		}
		if s != "" {
			bi := new(big.Int)
			if _, ok := bi.SetString(s, 10); !ok {
				return out, fmt.Errorf("pg/numeric int: invalid integer literal %q", s)
			}
			out.Int = bi
		}
	}
	if v, ok := m["exp"]; ok && v != nil {
		n, err := asInt32(v)
		if err != nil {
			return out, fmt.Errorf("pg/numeric exp: %w", err)
		}
		out.Exp = n
	}
	if v, ok := m["nan"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/numeric nan: %w", err)
		}
		out.NaN = b
	}
	if v, ok := m["infinitymodifier"]; ok && v != nil {
		// pgtype.InfinityModifier is an int8 (only -1/0/1 are meaningful,
		// but the width is what bounds the decode).
		n, err := asInt8(v)
		if err != nil {
			return out, fmt.Errorf("pg/numeric infinitymodifier: %w", err)
		}
		out.InfinityModifier = pgtype.InfinityModifier(n)
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/numeric valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func intervalFromJSON(m map[string]any) (pgtype.Interval, error) {
	out := pgtype.Interval{}
	if v, ok := m["microseconds"]; ok && v != nil {
		n, err := asInt64(v)
		if err != nil {
			return out, fmt.Errorf("pg/interval microseconds: %w", err)
		}
		out.Microseconds = n
	}
	if v, ok := m["days"]; ok && v != nil {
		n, err := asInt32(v)
		if err != nil {
			return out, fmt.Errorf("pg/interval days: %w", err)
		}
		out.Days = n
	}
	if v, ok := m["months"]; ok && v != nil {
		n, err := asInt32(v)
		if err != nil {
			return out, fmt.Errorf("pg/interval months: %w", err)
		}
		out.Months = n
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/interval valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func timeFromJSON(m map[string]any) (pgtype.Time, error) {
	out := pgtype.Time{}
	if v, ok := m["microseconds"]; ok && v != nil {
		n, err := asInt64(v)
		if err != nil {
			return out, fmt.Errorf("pg/time microseconds: %w", err)
		}
		out.Microseconds = n
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/time valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func bitsFromJSON(m map[string]any) (pgtype.Bits, error) {
	out := pgtype.Bits{}
	if v, ok := m["bytes"]; ok && v != nil {
		switch t := v.(type) {
		case string:
			b, err := base64.StdEncoding.DecodeString(t)
			if err != nil {
				return out, fmt.Errorf("pg/bits bytes: %w", err)
			}
			out.Bytes = b
		case []any:
			// Backward-compat with hand-edited fixtures that wrote
			// bytes as a sequence of small ints (mirrors the
			// equivalent fall-through in decodePgBitsMapping).
			b := make([]byte, 0, len(t))
			for i, e := range t {
				n, err := asUint8(e)
				if err != nil {
					return out, fmt.Errorf("pg/bits bytes[%d]: %w", i, err)
				}
				b = append(b, n)
			}
			out.Bytes = b
		default:
			return out, fmt.Errorf("pg/bits bytes: unexpected JSON type %T", v)
		}
	}
	if v, ok := m["len"]; ok && v != nil {
		n, err := asInt32(v)
		if err != nil {
			return out, fmt.Errorf("pg/bits len: %w", err)
		}
		out.Len = n
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/bits valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func vec2FromJSON(v any) (pgtype.Vec2, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return pgtype.Vec2{}, fmt.Errorf("pg vec2: expected object, got %T", v)
	}
	out := pgtype.Vec2{}
	if x, ok := m["x"]; ok && x != nil {
		f, err := asFloat64(x)
		if err != nil {
			return out, fmt.Errorf("pg vec2 x: %w", err)
		}
		out.X = f
	}
	if y, ok := m["y"]; ok && y != nil {
		f, err := asFloat64(y)
		if err != nil {
			return out, fmt.Errorf("pg vec2 y: %w", err)
		}
		out.Y = f
	}
	return out, nil
}

func vec2SeqFromJSON(v any) ([]pgtype.Vec2, error) {
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("pg vec2 seq: expected array, got %T", v)
	}
	out := make([]pgtype.Vec2, 0, len(arr))
	for i, e := range arr {
		p, err := vec2FromJSON(e)
		if err != nil {
			return nil, fmt.Errorf("pg vec2 seq[%d]: %w", i, err)
		}
		out = append(out, p)
	}
	return out, nil
}

func pointFromJSON(m map[string]any) (pgtype.Point, error) {
	out := pgtype.Point{}
	if v, ok := m["p"]; ok && v != nil {
		p, err := vec2FromJSON(v)
		if err != nil {
			return out, fmt.Errorf("pg/point p: %w", err)
		}
		out.P = p
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/point valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func lsegFromJSON(m map[string]any) (pgtype.Lseg, error) {
	out := pgtype.Lseg{}
	if v, ok := m["p"]; ok && v != nil {
		ps, err := vec2SeqFromJSON(v)
		if err != nil {
			return out, fmt.Errorf("pg/lseg p: %w", err)
		}
		if len(ps) != 2 {
			return out, fmt.Errorf("pg/lseg p: expected 2 vec2, got %d", len(ps))
		}
		out.P = [2]pgtype.Vec2{ps[0], ps[1]}
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/lseg valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func boxFromJSON(m map[string]any) (pgtype.Box, error) {
	out := pgtype.Box{}
	if v, ok := m["p"]; ok && v != nil {
		ps, err := vec2SeqFromJSON(v)
		if err != nil {
			return out, fmt.Errorf("pg/box p: %w", err)
		}
		if len(ps) != 2 {
			return out, fmt.Errorf("pg/box p: expected 2 vec2, got %d", len(ps))
		}
		out.P = [2]pgtype.Vec2{ps[0], ps[1]}
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/box valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func lineFromJSON(m map[string]any) (pgtype.Line, error) {
	out := pgtype.Line{}
	for _, k := range []string{"a", "b", "c"} {
		if v, ok := m[k]; ok && v != nil {
			f, err := asFloat64(v)
			if err != nil {
				return out, fmt.Errorf("pg/line %s: %w", k, err)
			}
			switch k {
			case "a":
				out.A = f
			case "b":
				out.B = f
			case "c":
				out.C = f
			}
		}
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/line valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func pathFromJSON(m map[string]any) (pgtype.Path, error) {
	out := pgtype.Path{}
	if v, ok := m["p"]; ok && v != nil {
		ps, err := vec2SeqFromJSON(v)
		if err != nil {
			return out, fmt.Errorf("pg/path p: %w", err)
		}
		out.P = ps
	}
	if v, ok := m["closed"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/path closed: %w", err)
		}
		out.Closed = b
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/path valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func polygonFromJSON(m map[string]any) (pgtype.Polygon, error) {
	out := pgtype.Polygon{}
	if v, ok := m["p"]; ok && v != nil {
		ps, err := vec2SeqFromJSON(v)
		if err != nil {
			return out, fmt.Errorf("pg/polygon p: %w", err)
		}
		out.P = ps
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/polygon valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func circleFromJSON(m map[string]any) (pgtype.Circle, error) {
	out := pgtype.Circle{}
	if v, ok := m["p"]; ok && v != nil {
		p, err := vec2FromJSON(v)
		if err != nil {
			return out, fmt.Errorf("pg/circle p: %w", err)
		}
		out.P = p
	}
	if v, ok := m["r"]; ok && v != nil {
		f, err := asFloat64(v)
		if err != nil {
			return out, fmt.Errorf("pg/circle r: %w", err)
		}
		out.R = f
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/circle valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func tidFromJSON(m map[string]any) (pgtype.TID, error) {
	out := pgtype.TID{}
	if v, ok := m["blocknumber"]; ok && v != nil {
		n, err := asUint32(v)
		if err != nil {
			return out, fmt.Errorf("pg/tid blocknumber: %w", err)
		}
		out.BlockNumber = n
	}
	if v, ok := m["offsetnumber"]; ok && v != nil {
		n, err := asUint16(v)
		if err != nil {
			return out, fmt.Errorf("pg/tid offsetnumber: %w", err)
		}
		out.OffsetNumber = n
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/tid valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func tsvectorFromJSON(m map[string]any) (pgtype.TSVector, error) {
	out := pgtype.TSVector{}
	if v, ok := m["lexemes"]; ok && v != nil {
		arr, ok := v.([]any)
		if !ok {
			return out, fmt.Errorf("pg/tsvector lexemes: expected array, got %T", v)
		}
		out.Lexemes = make([]pgtype.TSVectorLexeme, 0, len(arr))
		for i, e := range arr {
			lm, ok := e.(map[string]any)
			if !ok {
				return out, fmt.Errorf("pg/tsvector lexemes[%d]: expected object, got %T", i, e)
			}
			lex := pgtype.TSVectorLexeme{}
			if w, ok := lm["word"]; ok && w != nil {
				s, err := asString(w)
				if err != nil {
					return out, fmt.Errorf("pg/tsvector lexemes[%d] word: %w", i, err)
				}
				lex.Word = s
			}
			if pv, ok := lm["positions"]; ok && pv != nil {
				parr, ok := pv.([]any)
				if !ok {
					return out, fmt.Errorf("pg/tsvector lexemes[%d] positions: expected array, got %T", i, pv)
				}
				lex.Positions = make([]pgtype.TSVectorPosition, 0, len(parr))
				for j, pe := range parr {
					pm, ok := pe.(map[string]any)
					if !ok {
						return out, fmt.Errorf("pg/tsvector lexemes[%d] positions[%d]: expected object, got %T", i, j, pe)
					}
					pos := pgtype.TSVectorPosition{}
					if pn, ok := pm["position"]; ok && pn != nil {
						n, err := asUint16(pn)
						if err != nil {
							return out, fmt.Errorf("pg/tsvector lexemes[%d] positions[%d] position: %w", i, j, err)
						}
						pos.Position = n
					}
					if wn, ok := pm["weight"]; ok && wn != nil {
						// pgtype.TSVectorWeight is a byte — it carries the
						// ASCII weight letter ('A'..'D') or 0.
						n, err := asUint8(wn)
						if err != nil {
							return out, fmt.Errorf("pg/tsvector lexemes[%d] positions[%d] weight: %w", i, j, err)
						}
						pos.Weight = pgtype.TSVectorWeight(n)
					}
					lex.Positions = append(lex.Positions, pos)
				}
			}
			out.Lexemes = append(out.Lexemes, lex)
		}
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/tsvector valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func hstoreFromJSON(m map[string]any) (pgtype.Hstore, error) {
	v, ok := m["values"]
	if !ok || v == nil {
		return pgtype.Hstore{}, nil
	}
	inner, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("pg/hstore values: expected object, got %T", v)
	}
	out := make(pgtype.Hstore, len(inner))
	for k, val := range inner {
		if val == nil {
			out[k] = nil
			continue
		}
		s, err := asString(val)
		if err != nil {
			return nil, fmt.Errorf("pg/hstore[%q]: %w", k, err)
		}
		ss := s
		out[k] = &ss
	}
	return out, nil
}

func rangeFromJSON(m map[string]any) (pgtype.Range[any], error) {
	out := pgtype.Range[any]{}
	if v, ok := m["lower"]; ok {
		rec, err := recoverCellFromJSON(v)
		if err != nil {
			return out, fmt.Errorf("pg/range lower: %w", err)
		}
		out.Lower = rec
	}
	if v, ok := m["upper"]; ok {
		rec, err := recoverCellFromJSON(v)
		if err != nil {
			return out, fmt.Errorf("pg/range upper: %w", err)
		}
		out.Upper = rec
	}
	if v, ok := m["lowertype"]; ok && v != nil {
		// pgtype.BoundType is a byte holding the ASCII bound marker
		// ('i', 'e', 'U', 'E' — see pgtype/range.go).
		n, err := asUint8(v)
		if err != nil {
			return out, fmt.Errorf("pg/range lowertype: %w", err)
		}
		out.LowerType = pgtype.BoundType(n)
	}
	if v, ok := m["uppertype"]; ok && v != nil {
		n, err := asUint8(v)
		if err != nil {
			return out, fmt.Errorf("pg/range uppertype: %w", err)
		}
		out.UpperType = pgtype.BoundType(n)
	}
	if v, ok := m["valid"]; ok && v != nil {
		b, err := asBool(v)
		if err != nil {
			return out, fmt.Errorf("pg/range valid: %w", err)
		}
		out.Valid = b
	}
	return out, nil
}

func multirangeFromJSON(m map[string]any) (pgtype.Multirange[pgtype.Range[any]], error) {
	v, ok := m["values"]
	if !ok || v == nil {
		return pgtype.Multirange[pgtype.Range[any]]{}, nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("pg/multirange values: expected array, got %T", v)
	}
	out := make(pgtype.Multirange[pgtype.Range[any]], 0, len(arr))
	for i, e := range arr {
		em, ok := e.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("pg/multirange[%d]: expected object, got %T", i, e)
		}
		r, err := rangeFromJSON(em)
		if err != nil {
			return nil, fmt.Errorf("pg/multirange[%d]: %w", i, err)
		}
		out = append(out, r)
	}
	return out, nil
}

func decodeJSONBinary(v any) ([]byte, error) {
	s, err := asString(v)
	if err != nil {
		return nil, fmt.Errorf("$pgtype binary: %w", err)
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("$pgtype binary: %w", err)
	}
	return b, nil
}

func decodeJSONTimestamp(v any) (time.Time, error) {
	s, err := asString(v)
	if err != nil {
		return time.Time{}, fmt.Errorf("$pgtype timestamp: %w", err)
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	// Go's RFC3339 layouts only accept a 4-digit year, but Postgres timestamps
	// (and our RFC3339Nano encoder, which uses time.Time.Format) can carry years
	// up to 6 digits — Postgres' max is 294276 — plus negative years, which
	// time.Time.Format renders with a signed leading '-' (e.g.
	// "-0753-04-21T00:00:00Z"), not a "BC" suffix. Such values fail the layouts
	// above with "cannot parse … as \"-\"". Re-parse with the year normalized to
	// 4 digits, then restore the real (possibly negative) year.
	if t, err := parseWideYearRFC3339(s); err == nil {
		return t, nil
	}
	// Surface the standard-layout error — it's the most recognizable.
	_, err = time.Parse(time.RFC3339Nano, s)
	return time.Time{}, fmt.Errorf("$pgtype timestamp: %w", err)
}

// parseWideYearRFC3339 parses an RFC3339[Nano] timestamp whose year is not
// exactly 4 digits (e.g. "149206-12-15T16:39:16.394721Z" or a negative year),
// which time.Parse's "2006" layout token rejects. It splits off the year,
// reparses the remainder with a 4-digit placeholder, and rebuilds via time.Date
// so the fractional seconds and timezone offset are preserved exactly.
func parseWideYearRFC3339(s string) (time.Time, error) {
	neg := false
	body := s
	if strings.HasPrefix(body, "-") { // signed leading '-' => negative year
		neg = true
		body = body[1:]
	}
	dash := strings.IndexByte(body, '-') // first '-' terminates the year field
	if dash <= 0 {
		return time.Time{}, fmt.Errorf("no year separator in %q", s)
	}
	year, err := strconv.Atoi(body[:dash])
	if err != nil {
		return time.Time{}, fmt.Errorf("bad year in %q: %w", s, err)
	}
	norm := "0000" + body[dash:] // placeholder 4-digit year for the std layout
	t, err := time.Parse(time.RFC3339Nano, norm)
	if err != nil {
		if t, err = time.Parse(time.RFC3339, norm); err != nil {
			return time.Time{}, err
		}
	}
	if neg {
		year = -year
	}
	// In the offset the text gave: time.Parse gives the Local location
	// when the offset is Local's in year 0, and time.Date in Local applies
	// Local's offset of the real year (a local mean time, seconds off,
	// before standard time zones).
	loc := time.UTC
	if _, off := t.Zone(); off != 0 {
		loc = time.FixedZone("", off)
	}
	return time.Date(year, t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(),
		t.Nanosecond(), loc), nil
}

func decodeJSONPrefix(v any) (netip.Prefix, error) {
	s, err := asString(v)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("pg/prefix: %w", err)
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("pg/prefix: %w", err)
	}
	return p, nil
}

// decodeJSONHWAddr is the net.HardwareAddr a {"macaddr": v} object holds:
// v the $pgtype: binary wrapper of its bytes, as the encoder has always
// written it. Any other v (a MAC address's text, a base64 string) is not a
// macaddr cell's but a document's, and its object is read back as the
// document (recoverPgMappingFromJSON).
func decodeJSONHWAddr(v any) (net.HardwareAddr, error) {
	if w, ok := v.(map[string]any); ok {
		if b, ok := jsonBinaryWrapper(w); ok {
			return net.HardwareAddr(b), nil
		}
	}
	return nil, fmt.Errorf("pg/macaddr: expected {$pgtype: binary, data: ...} envelope, got %T", v)
}

func rawCellFromJSON(m map[string]any) (PostgresV3CellRaw, error) {
	out := PostgresV3CellRaw{}
	if v, ok := m["format"]; ok && v != nil {
		n, err := asInt16(v)
		if err != nil {
			return out, fmt.Errorf("pg/raw format: %w", err)
		}
		out.Format = n
	}
	if v, ok := m["bytes"]; ok && v != nil {
		s, err := asString(v)
		if err != nil {
			return out, fmt.Errorf("pg/raw bytes: %w", err)
		}
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return out, fmt.Errorf("pg/raw bytes: %w", err)
		}
		out.Bytes = b
	}
	return out, nil
}

// ===== JSON-side primitive extractors =====

// asInt64 handles every shape a parsed JSON number can take. With
// json.Decoder.UseNumber the wire scalar arrives as json.Number, but
// hand-built map[string]any fixtures from Go code may carry int / int32
// / int64 / float64 directly.
func asInt64(v any) (int64, error) {
	switch t := v.(type) {
	case json.Number:
		return t.Int64()
	case float64:
		return floatToInt64(t)
	case float32:
		return floatToInt64(float64(t))
	case int:
		return int64(t), nil
	case int8:
		return int64(t), nil
	case int16:
		return int64(t), nil
	case int32:
		return int64(t), nil
	case int64:
		return t, nil
	case uint:
		// uint is 64 bits wide on every 64-bit platform keploy ships, so
		// it is exactly as wide as the uint64 arm below and wraps
		// identically — uint(math.MaxUint64) would otherwise come back
		// as -1. Guard with the same bound; on a 32-bit build the
		// comparison is simply never true.
		if uint64(t) > math.MaxInt64 {
			return 0, fmt.Errorf("value %d out of range for int64", t)
		}
		return int64(t), nil
	case uint8:
		return int64(t), nil
	case uint16:
		return int64(t), nil
	case uint32:
		return int64(t), nil
	case uint64:
		// As wide as int64 (see the uint arm). Wrapping here would hand
		// back a negative count for a legitimately huge literal.
		if t > math.MaxInt64 {
			return 0, fmt.Errorf("value %d out of range for int64", t)
		}
		return int64(t), nil
	case string:
		n, err := strconv.ParseInt(t, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid int64 string %q: %w", t, err)
		}
		return n, nil
	}
	return 0, fmt.Errorf("expected number, got %T", v)
}

// floatToInt64 truncates f toward zero, rejecting the inputs for which
// Go leaves the float→int conversion implementation-defined: NaN, ±Inf
// and anything outside int64's range (on amd64 they all land on
// math.MinInt64, which is indistinguishable from a real value).
// Fractional in-range floats still truncate, which is the behaviour
// hand-built map fixtures have always had.
//
// The bound is the power of two rather than math.MaxInt64 because
// MaxInt64 is not exactly representable in float64 — it rounds up to
// 2^63, so `f > math.MaxInt64` would let 2^63 itself slip through.
func floatToInt64(f float64) (int64, error) {
	const limit = 1 << 63 // untyped, so it converts to an exact float64 here
	if math.IsNaN(f) || f >= limit || f < -limit {
		return 0, fmt.Errorf("value %v out of range for int64", f)
	}
	return int64(f), nil
}

// ===== Range-checked narrowing =====
//
// Every pgtype field below is narrower than the int64 asInt64 hands
// back, and Go's conversions truncate silently — int32(1<<31) is
// -2147483648, uint16(65536) is 0, uint8(-1) is 255. The JSON being
// decoded is a mock file users hand-edit and keploy round-trips, so an
// out-of-range literal must be REJECTED, not rewritten into a
// different, plausible-looking value that then replays as if the user
// had written it.
//
// The YAML path never had this hole: yaml.v3 decodes each field
// straight into its target width (decodePgNumericMapping reads `exp`
// into an int32 and `infinitymodifier` into an int8) and errors on
// overflow. These helpers give the JSON path the same guarantee, and
// callers keep wrapping the result with the existing per-field prefix
// ("pg/numeric exp: ...") so the field name stays in the message.

func asInt8(v any) (int8, error) {
	n, err := asInt64(v)
	if err != nil {
		return 0, err
	}
	if n < math.MinInt8 || n > math.MaxInt8 {
		return 0, fmt.Errorf("value %d out of range for int8", n)
	}
	return int8(n), nil
}

func asInt16(v any) (int16, error) {
	n, err := asInt64(v)
	if err != nil {
		return 0, err
	}
	if n < math.MinInt16 || n > math.MaxInt16 {
		return 0, fmt.Errorf("value %d out of range for int16", n)
	}
	return int16(n), nil
}

func asInt32(v any) (int32, error) {
	n, err := asInt64(v)
	if err != nil {
		return 0, err
	}
	if n < math.MinInt32 || n > math.MaxInt32 {
		return 0, fmt.Errorf("value %d out of range for int32", n)
	}
	return int32(n), nil
}

func asUint8(v any) (uint8, error) {
	n, err := asInt64(v)
	if err != nil {
		return 0, err
	}
	if n < 0 || n > math.MaxUint8 {
		return 0, fmt.Errorf("value %d out of range for uint8", n)
	}
	return uint8(n), nil
}

func asUint16(v any) (uint16, error) {
	n, err := asInt64(v)
	if err != nil {
		return 0, err
	}
	if n < 0 || n > math.MaxUint16 {
		return 0, fmt.Errorf("value %d out of range for uint16", n)
	}
	return uint16(n), nil
}

func asUint32(v any) (uint32, error) {
	n, err := asInt64(v)
	if err != nil {
		return 0, err
	}
	if n < 0 || n > math.MaxUint32 {
		return 0, fmt.Errorf("value %d out of range for uint32", n)
	}
	return uint32(n), nil
}

func asFloat64(v any) (float64, error) {
	switch t := v.(type) {
	case json.Number:
		return t.Float64()
	case float64:
		return t, nil
	case float32:
		return float64(t), nil
	case int:
		return float64(t), nil
	case int32:
		return float64(t), nil
	case int64:
		return float64(t), nil
	case map[string]any:
		// `$pgtype: float` envelope (see floatToJSON) — only emitted for
		// non-finite floats. Recovering here keeps Vec2/Line/Circle field
		// decoders symmetric with the encoder: a NaN/±Inf coordinate of a
		// geometric pgtype round-trips back to the same Go float64 (a -0
		// is the number -0.0, a json.Number).
		if disc, ok := t[jsonPgTypeKey].(string); ok && disc == jsonPgTypeFloat {
			f, err := decodeJSONFloat(t["value"])
			if err != nil {
				return 0, err
			}
			return f.(float64), nil
		}
	}
	return 0, fmt.Errorf("expected number, got %T", v)
}

func asBool(v any) (bool, error) {
	if b, ok := v.(bool); ok {
		return b, nil
	}
	return false, fmt.Errorf("expected bool, got %T", v)
}

func asString(v any) (string, error) {
	if s, ok := v.(string); ok {
		return s, nil
	}
	return "", fmt.Errorf("expected string, got %T", v)
}

// isJSONUUIDBytes reports whether v, a {"uuid": v} object's value, is the
// $pgtype: binary wrapper of 16 bytes that cellValueToJSON writes for a
// [16]uint8: a JSON document's {"uuid": "<text>"} is no such wrapper, and
// stays the document's.
func isJSONUUIDBytes(v any) bool {
	w, ok := v.(map[string]any)
	if !ok || w[jsonPgTypeKey] != jsonPgTypeBinary || len(w) != 2 {
		return false
	}
	data, ok := w["data"].(string)
	if !ok {
		return false
	}
	b, err := base64.StdEncoding.DecodeString(data)
	return err == nil && len(b) == 16
}

// decodeJSONUUIDBytes is the [16]uint8 a {"uuid": wrapper} object holds
// (isJSONUUIDBytes).
func decodeJSONUUIDBytes(v any) (any, error) {
	b, err := base64.StdEncoding.DecodeString(v.(map[string]any)["data"].(string))
	if err != nil || len(b) != 16 {
		return nil, fmt.Errorf("PostgresV3Cell: pg/uuid: want 16 bytes")
	}
	var u [16]uint8
	copy(u[:], b)
	return u, nil
}
