package models

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"math"
	"math/big"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"go.mongodb.org/mongo-driver/v2/bson"
	yaml "gopkg.in/yaml.v3"
)

// pgxText is txt, a value of type oid in text, as pgx decodes it at record
// time.
func pgxText(t *testing.T, oid uint32, txt string) (any, error) {
	t.Helper()
	m := pgtype.NewMap()
	typ, ok := m.TypeForOID(oid)
	if !ok {
		t.Fatalf("no type %d", oid)
	}
	return typ.Codec.DecodeValue(m, oid, pgtype.TextFormatCode, []byte(txt))
}

// An array column's elements (at any depth: numeric, interval, time, range,
// point, lseg, box, polygon, path, line, circle, tid, tsvector, inet and
// cidr), a range column's bounds, a multirange column's ranges and a
// point column come back from mocks.yaml as the pgtype values pgx decoded
// them into at record time, by the column's type: as mappings of keploy's
// field words (or strings), no replay could encode them for the column
// ("unable to encode map[...] into binary format for _numeric") and no
// reader could read them as the values. A statement's bound values a
// recording kept decoded likewise, by ParamOIDs.
func TestAPostgresAnswersArraysAndRangesComeBackFromYAMLByTheirColumnsType(t *testing.T) {
	from := time.Date(2026, 10, 24, 10, 30, 45, 0, time.UTC)
	num := pgtype.Numeric{Int: big.NewInt(12345), Exp: -2, Valid: true}
	nan := pgtype.Numeric{NaN: true, Valid: true}
	span := pgtype.Range[any]{Lower: from, Upper: from.Add(time.Hour), LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true}
	nums := pgtype.Range[any]{Lower: pgtype.Numeric{Int: big.NewInt(15), Exp: -1, Valid: true}, Upper: num, LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true}
	ints := pgtype.Range[any]{Lower: int64(3), Upper: int64(9), LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true}
	cols := []struct {
		oid uint32
		v   any
	}{
		{pgtype.NumericArrayOID, []any{num, nil, nan}},
		{pgtype.NumericArrayOID, []any{[]any{num}, []any{nil}}},
		{pgtype.IntervalArrayOID, []any{pgtype.Interval{Microseconds: 90e6, Days: 1, Valid: true}}},
		{pgtype.TimeArrayOID, []any{pgtype.Time{Microseconds: 3600e6, Valid: true}, nil}},
		{pgtype.TsrangeArrayOID, []any{span}},
		{pgtype.NumrangeArrayOID, []any{nums}},
		{pgtype.NumrangeOID, nums},
		{pgtype.Int4multirangeOID, pgtype.Multirange[pgtype.Range[any]]{ints, ints}},
		{pgtype.TsmultirangeOID, pgtype.Multirange[pgtype.Range[any]]{span}},
	}
	// Each as pgx decodes it at record time.
	for oid, txt := range map[uint32]string{
		pgtype.PointOID:          `(1.5,2)`,
		pgtype.PointArrayOID:     `{"(1.5,2)",NULL}`,
		pgtype.LsegArrayOID:      `{"[(1,2),(3.5,4)]"}`,
		pgtype.BoxArrayOID:       `{"(3.5,4),(1,2)"}`,
		pgtype.PolygonArrayOID:   `{"((0,0),(1,0),(1,1))"}`,
		pgtype.PathArrayOID:      `{"[(0,0),(1,1)]"}`,
		pgtype.LineArrayOID:      `{"{1,-1,0.5}"}`,
		pgtype.CircleArrayOID:    `{"<(1,2),3.5>"}`,
		pgtype.TIDArrayOID:       `{"(17,3)"}`,
		pgtype.InetArrayOID:      `{10.0.0.1/32,::1/128}`,
		pgtype.CIDRArrayOID:      `{10.0.0.0/8}`,
		pgtype.TSVectorArrayOID:  `{"'a':1 'cat':2A"}`,
		pgtype.NumericArrayOID:   `{{1.5,NaN},{Infinity,NULL}}`,
		pgtype.TimeArrayOID:      `{10:30:45}`,
		pgtype.IntervalArrayOID:  `{"1 day 00:01:30"}`,
		pgtype.Int8multirangeOID: `{[3,9),[12,20)}`,
	} {
		v, err := pgxText(t, oid, txt)
		if err != nil {
			t.Fatalf("%d %s: %v", oid, txt, err)
		}
		cols = append(cols, struct {
			oid uint32
			v   any
		}{oid, v})
	}
	resp := PostgresV3Response{Rows: []PostgresV3Cells{{}}}
	q := PostgresV3QuerySpec{SQLNormalized: "SELECT f($1)"}
	for _, c := range cols {
		resp.RowDescription = append(resp.RowDescription, PostgresV3ColumnDescriptor{Name: "c", TypeOID: c.oid})
		resp.Rows[0] = append(resp.Rows[0], NewValueCell(c.v))
		q.ParamOIDs = append(q.ParamOIDs, c.oid)
		q.BindValues = append(q.BindValues, NewValueCell(c.v))
	}
	q.Response = &resp
	body, err := yaml.Marshal(q)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back PostgresV3QuerySpec
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	for i, c := range cols {
		if got := back.Response.Rows[0][i].Value; !reflect.DeepEqual(got, c.v) {
			t.Errorf("column %d (type %d) came back as %#v, want %#v", i, c.oid, got, c.v)
		}
		if got := back.BindValues[i].Value; !reflect.DeepEqual(got, c.v) {
			t.Errorf("bound value %d (type %d) came back as %#v, want %#v", i, c.oid, got, c.v)
		}
		if _, err := back.Response.Rows[0][i].GobEncode(); err != nil {
			t.Errorf("column %d does not gob-encode for the agent after its reload: %v", i, err)
		}
	}
}

// Only a value of a type keploy's YAML writes in a form of its own is read
// by its column's type: an array of json or jsonb documents with a shape's
// keys, a column of no stated type, and a value that is not the column
// type's shape stay what yaml.v3 makes of them, as before. (A top-level
// document with a shape's exact keys and kinds is still read as that shape
// by the cell's own decode, as before.)
func TestAPostgresDocumentWithAShapesKeysComesBackFromYAMLAsTheDocument(t *testing.T) {
	timeDoc := map[string]any{"microseconds": 5, "valid": true}
	numDoc := map[string]any{"int": "1", "exp": 0, "nan": false, "infinitymodifier": 0, "valid": true}
	cols := []struct {
		oid uint32
		v   any
	}{
		{pgtype.JSONBOID, []any{timeDoc, timeDoc}},
		{pgtype.JSONOID, []any{numDoc, numDoc}},
		{pgtype.JSONBArrayOID, []any{timeDoc}},
		{0, []any{timeDoc}},
		{pgtype.NumericArrayOID, []any{timeDoc}},
		{pgtype.TimeArrayOID, []any{numDoc}},
		// An array column whose cell is no array, an element whose shape
		// does not decode, a multirange holding no range, a point column
		// with a lseg's keys plus another, an inet[] element that is no
		// prefix.
		{pgtype.NumericArrayOID, map[string]any{"a": "x"}},
		{pgtype.NumericArrayOID, []any{map[string]any{"int": "1x", "exp": 0, "nan": false, "infinitymodifier": 0, "valid": true}}},
		{pgtype.Int4multirangeOID, []any{"x"}},
		{pgtype.PointOID, map[string]any{"p": "x", "valid": true, "z": 1}},
		// A point column whose p is no point, one with a point's keys
		// plus another, and a multirange column holding a mapping.
		{pgtype.PointOID, map[string]any{"p": "x", "valid": true}},
		{pgtype.PointOID, map[string]any{"p": map[string]any{"x": 1, "y": 2}, "valid": true, "z": 1}},
		{pgtype.Int4multirangeOID, map[string]any{"a": 1}},
		{pgtype.InetArrayOID, []any{"x"}},
	}
	resp := PostgresV3Response{Rows: []PostgresV3Cells{{}, {}}}
	for _, c := range cols {
		resp.RowDescription = append(resp.RowDescription, PostgresV3ColumnDescriptor{Name: "c", TypeOID: c.oid})
		resp.Rows[0] = append(resp.Rows[0], NewValueCell(c.v))
	}
	// A row longer than the description: its extra cell is read as before.
	resp.Rows[1] = append(append(resp.Rows[1], resp.Rows[0]...), NewValueCell([]any{timeDoc}))
	body, err := yaml.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back PostgresV3Response
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	for r, row := range back.Rows {
		for i, c := range row {
			var want any = []any{timeDoc}
			if i < len(cols) {
				want = cols[i].v
			}
			if !reflect.DeepEqual(c.Value, want) {
				t.Errorf("row %d column %d came back as %#v, want %#v", r, i, c.Value, want)
			}
		}
	}
}

// A statement whose bound values outnumber its ParamOIDs (no parameter types
// seen) loads, and its values beyond them are read as before.
func TestAPostgresStatementWithMoreBindsThanTypesComesBackFromYAML(t *testing.T) {
	q := PostgresV3QuerySpec{SQLNormalized: "SELECT f($1, $2)", ParamOIDs: []uint32{pgtype.NumericArrayOID},
		BindValues: PostgresV3Cells{NewValueCell([]any{map[string]any{"a": 1}}), NewValueCell([]any{map[string]any{"b": 2}})}}
	body, err := yaml.Marshal(q)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back PostgresV3QuerySpec
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	if !reflect.DeepEqual(back.BindValues[1].Value, []any{map[string]any{"b": 2}}) {
		t.Errorf("came back as %#v", back.BindValues[1].Value)
	}
}

// A geometric value's -0, NaN and infinite coordinates come back from
// YAML as themselves when read by their column's type, alone (a point,
// lseg, box or polygon, whose mapping only its type reads) and as an
// array's element: re-encoding the mapping to read it wrote a -0 as -0,
// which read back as 0.
func TestAPostgresAnswersGeometricSpecialFloatsComeBackFromYAMLByTheirColumnsType(t *testing.T) {
	nz := math.Copysign(0, -1)
	for _, f := range []float64{nz, math.NaN(), math.Inf(1), math.Inf(-1)} {
		pt := pgtype.Point{P: pgtype.Vec2{X: f, Y: 1.5}, Valid: true}
		cols := []struct {
			oid uint32
			v   any
		}{
			{pgtype.PointOID, pt},
			{pgtype.LsegOID, pgtype.Lseg{P: [2]pgtype.Vec2{{X: f, Y: 1.5}, {X: 2.5, Y: nz}}, Valid: true}},
			{pgtype.BoxOID, pgtype.Box{P: [2]pgtype.Vec2{{X: 2.5, Y: f}, {X: nz, Y: 1.5}}, Valid: true}},
			{pgtype.PolygonOID, pgtype.Polygon{P: []pgtype.Vec2{{X: f, Y: 1.5}, {X: nz, Y: 3.5}}, Valid: true}},
			{pgtype.PointArrayOID, []any{pt, nil}},
			{pgtype.CircleArrayOID, []any{pgtype.Circle{P: pgtype.Vec2{X: f, Y: nz}, R: 1.5, Valid: true}}},
			{pgtype.LineArrayOID, []any{pgtype.Line{A: f, B: 1.5, C: nz, Valid: true}}},
			{pgtype.PathArrayOID, []any{pgtype.Path{P: []pgtype.Vec2{{X: f, Y: nz}}, Closed: true, Valid: true}}},
			{pgtype.PolygonArrayOID, []any{pgtype.Polygon{P: []pgtype.Vec2{{X: nz, Y: f}}, Valid: true}}},
		}
		resp := PostgresV3Response{Rows: []PostgresV3Cells{{}}}
		for _, c := range cols {
			resp.RowDescription = append(resp.RowDescription, PostgresV3ColumnDescriptor{Name: "c", TypeOID: c.oid})
			resp.Rows[0] = append(resp.Rows[0], NewValueCell(c.v))
		}
		body, err := yaml.Marshal(resp)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var back PostgresV3Response
		if err := yaml.Unmarshal(body, &back); err != nil {
			t.Fatalf("unmarshal: %v\n%s", err, body)
		}
		for i, c := range cols {
			got := back.Rows[0][i].Value
			if !sameTypes(got, c.v) || !sameFloatBits(pgGeomFloats(got), pgGeomFloats(c.v)) {
				t.Errorf("%v: column %d (type %d) came back as %#v, want %#v", f, i, c.oid, got, c.v)
			}
		}
	}
}

// sameTypes reports whether got is of want's type, and so is each element
// of an array and each value of a map, at any depth.
func sameTypes(got, want any) bool {
	if reflect.TypeOf(got) != reflect.TypeOf(want) {
		return false
	}
	switch w := want.(type) {
	case []any:
		g := got.([]any)
		if len(g) != len(w) {
			return false
		}
		for i := range w {
			if !sameTypes(g[i], w[i]) {
				return false
			}
		}
	case map[string]any:
		g := got.(map[string]any)
		if len(g) != len(w) {
			return false
		}
		for k := range w {
			if !sameTypes(g[k], w[k]) {
				return false
			}
		}
	}
	return true
}

// A geometric value with a -0 in the codec's array map (an array of other
// lower bounds) and in its record map comes back from YAML as itself, read
// by its element's or field's type: only a plain array's elements were,
// so the mapping reached the replay, which re-encoded it with -0 as -0,
// read back as 0.
func TestAPostgresShapedArrayAndRecordComeBackFromYAMLByTheirTypes(t *testing.T) {
	nz := math.Copysign(0, -1)
	circle := pgtype.Circle{P: pgtype.Vec2{X: nz, Y: 1.5}, R: 2.5, Valid: true}
	point := pgtype.Point{P: pgtype.Vec2{X: 1.5, Y: nz}, Valid: true}
	cols := []struct {
		oid uint32
		v   any
	}{
		{pgtype.CircleArrayOID, map[string]any{"dims": []any{1}, "lower_bounds": []any{0}, "elements": []any{circle}}},
		{pgtype.PointArrayOID, map[string]any{"dims": []any{2}, "lower_bounds": []any{1}, "elements": []any{point, nil}, "null_bitmap": true}},
		{pgtype.RecordOID, map[string]any{"oids": []any{718, 600, 23}, "fields": []any{circle, point, 7}}}, // an int field reads back as yaml.v3 reads an int
	}
	resp := PostgresV3Response{Rows: []PostgresV3Cells{{}}}
	for _, c := range cols {
		resp.RowDescription = append(resp.RowDescription, PostgresV3ColumnDescriptor{Name: "c", TypeOID: c.oid})
		resp.Rows[0] = append(resp.Rows[0], NewValueCell(c.v))
	}
	body, err := yaml.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back PostgresV3Response
	if err := yaml.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	for i, c := range cols {
		got := back.Rows[0][i].Value
		elems, key := "elements", "elements"
		if c.oid == pgtype.RecordOID {
			elems, key = "fields", "fields"
		}
		g, _ := got.(map[string]any)
		w := c.v.(map[string]any)
		if g == nil || !sameTypes(g[key], w[elems]) || !sameFloatBits(pgGeomFloats(g[key]), pgGeomFloats(w[elems])) {
			t.Errorf("column %d (type %d) came back as %#v, want %#v\n%s", i, c.oid, got, c.v, body)
		}
	}
}

// A float8 or float4 of 1e19 an older JSON mock store wrote in all its
// digits (as a released keploy writes it), alone, in a float8[] and as a
// bound value, comes back as the float by its column's or parameter's
// type: the digits read back as a uint64, which no float type encodes. An
// xid8 of the same digits stays the uint64 it is.
func TestAPostgresOlderJSONWholeFloatComesBackByItsColumnsType(t *testing.T) {
	// As encoding/json wrote the statement with each value 1e19 (a
	// released keploy's store).
	const old = `{"sqlNormalized":"SELECT f($1, $2)","paramOids":[701,5069],` +
		`"bindValues":[10000000000000000000,10000000000000000000],` +
		`"response":{"rowDescription":[{"name":"a","typeOid":701},{"name":"b","typeOid":700},{"name":"c","typeOid":1022},{"name":"d","typeOid":5069}],` +
		`"rows":[[10000000000000000000,10000000000000000000,[10000000000000000000,null],10000000000000000000]]}}`
	var back PostgresV3QuerySpec
	if err := json.Unmarshal([]byte(old), &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, old)
	}
	row := back.Response.Rows[0]
	for i, want := range []any{float64(1e19), float64(1e19), []any{float64(1e19), nil}, uint64(1e19)} {
		if !reflect.DeepEqual(row[i].Value, want) {
			t.Errorf("column %d came back as %#v, want %#v\n%s", i, row[i].Value, want, old)
		}
	}
	for i, want := range []any{float64(1e19), uint64(1e19)} {
		if !reflect.DeepEqual(back.BindValues[i].Value, want) {
			t.Errorf("bound value %d came back as %#v, want %#v\n%s", i, back.BindValues[i].Value, want, old)
		}
	}
}

// An inet[] and a cidr[], alone, in a record and in an array of other
// dimensions, are written to the JSON store as their elements' texts (a
// released keploy reads a $pgtype: array wrapper as a document, which no
// codec encodes) and come back as inets by their column's type.
func TestAPostgresInetArrayFromJSONComesBackByItsColumnsType(t *testing.T) {
	p := netip.MustParsePrefix("10.0.0.1/32")
	q := netip.MustParsePrefix("2001:db8::/32")
	r := PostgresV3Response{
		RowDescription: []PostgresV3ColumnDescriptor{
			{Name: "a", TypeOID: pgtype.InetArrayOID},
			{Name: "b", TypeOID: pgtype.CIDRArrayOID},
			{Name: "c", TypeOID: pgtype.RecordOID},
			{Name: "d", TypeOID: pgtype.InetArrayOID},
		},
		Rows: []PostgresV3Cells{{
			NewValueCell([]any{p, nil, q}),
			NewValueCell([]any{q}),
			NewValueCell(map[string]any{"oids": []any{int64(pgtype.InetOID), int64(pgtype.InetArrayOID)}, "fields": []any{p, []any{q}}}),
			NewValueCell(map[string]any{"dims": []any{int64(1)}, "lower_bounds": []any{int64(0)}, "elements": []any{p}}),
		}},
	}
	body, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if bytes.Contains(body, []byte("$pgtype")) {
		t.Errorf("an inet array written in a wrapper: %s", body)
	}
	var back PostgresV3Response
	if err := json.Unmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	want := []any{
		[]any{p, nil, q},
		[]any{q},
		map[string]any{"oids": []any{int64(pgtype.InetOID), int64(pgtype.InetArrayOID)}, "fields": []any{p, []any{q}}},
		map[string]any{"dims": []any{int64(1)}, "lower_bounds": []any{int64(0)}, "elements": []any{p}},
	}
	for i, w := range want {
		if !reflect.DeepEqual(back.Rows[0][i].Value, w) {
			t.Errorf("column %d came back as %#v, want %#v\n%s", i, back.Rows[0][i].Value, w, body)
		}
	}
}

// An answer's session settings (the TimeZone, DateStyle and IntervalStyle
// its rows were written in) come back through each encoding a mock store
// writes it in: YAML (mocks.yaml), JSON (the JSON store), gob (the
// sidecar's stream) and bson (Mongo), each under its key; an answer with
// none is written with no such keys, as a released keploy wrote it, and
// one a released keploy wrote reads back with none. (integrations' PG16
// sweep records, stores and replays them through the stores themselves.)
func TestAPostgresAnswersSessionSettingsComeBackFromEachStore(t *testing.T) {
	in := PostgresV3Response{
		RowDescription: []PostgresV3ColumnDescriptor{{Name: "t", TypeOID: pgtype.TimestamptzOID, Format: 1}},
		Rows:           []PostgresV3Cells{{NewValueCell(time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC))}},
		TimeZone:       "Asia/Kolkata",
		DateStyle:      "SQL, DMY",
		IntervalStyle:  PostgresV3SettingUnknown,
	}
	type store struct {
		name   string
		encode func(any) ([]byte, error)
		decode func([]byte, any) error
		keys   []string // the keys it writes them under
	}
	gobEncode := func(v any) ([]byte, error) {
		var b bytes.Buffer
		err := gob.NewEncoder(&b).Encode(v)
		return b.Bytes(), err
	}
	gobDecode := func(b []byte, v any) error { return gob.NewDecoder(bytes.NewReader(b)).Decode(v) }
	for _, s := range []store{
		{"yaml", yaml.Marshal, yaml.Unmarshal, []string{"timeZone:", "dateStyle:", "intervalStyle:"}},
		{"json", json.Marshal, json.Unmarshal, []string{`"timeZone":`, `"dateStyle":`, `"intervalStyle":`}},
		{"gob", gobEncode, gobDecode, nil},
		{"bson", bson.Marshal, bson.Unmarshal, []string{"time_zone\x00", "date_style\x00", "interval_style\x00"}},
	} {
		body, err := s.encode(&in)
		if err != nil {
			t.Fatalf("%s: encode: %v", s.name, err)
		}
		for _, key := range s.keys {
			if !bytes.Contains(body, []byte(key)) {
				t.Errorf("%s: written with no %q: %q", s.name, key, body)
			}
		}
		var back PostgresV3Response
		if err := s.decode(body, &back); err != nil {
			t.Fatalf("%s: decode: %v", s.name, err)
		}
		if back.TimeZone != in.TimeZone || back.DateStyle != in.DateStyle || back.IntervalStyle != in.IntervalStyle {
			t.Errorf("%s: settings came back as %q, %q, %q", s.name, back.TimeZone, back.DateStyle, back.IntervalStyle)
		}
		// An answer a released keploy wrote: no such fields.
		type released struct {
			RowDescription  []PostgresV3ColumnDescriptor `json:"rowDescription,omitempty" yaml:"rowDescription,omitempty" bson:"row_description,omitempty"`
			CommandComplete string                       `json:"commandComplete,omitempty" yaml:"commandComplete,omitempty" bson:"command_complete,omitempty"`
		}
		oldBody, err := s.encode(&released{RowDescription: in.RowDescription, CommandComplete: "SELECT 1"})
		if err != nil {
			t.Fatalf("%s: encode a released answer: %v", s.name, err)
		}
		var old PostgresV3Response
		if err := s.decode(oldBody, &old); err != nil || old.CommandComplete != "SELECT 1" || len(old.RowDescription) != 1 || old.RowDescription[0].TypeOID != 1184 || old.TimeZone != "" || old.DateStyle != "" || old.IntervalStyle != "" {
			t.Errorf("%s: a released keploy's answer read back as %+v, %v", s.name, old, err)
		}
		none := in
		none.TimeZone, none.DateStyle, none.IntervalStyle = "", "", ""
		if body, err = s.encode(&none); err != nil {
			t.Fatalf("%s: encode: %v", s.name, err)
		}
		for _, key := range []string{"timeZone", "dateStyle", "intervalStyle", "time_zone", "date_style", "interval_style"} {
			if s.name != "gob" && bytes.Contains(body, []byte(key)) {
				t.Errorf("%s: an answer with no settings is written with %s: %s", s.name, key, body)
			}
		}
	}
}
