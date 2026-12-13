package yaml

import (
	"bytes"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	yamlLib "gopkg.in/yaml.v3"
)

// Places a string sits in a recorded mock: a mapping value at each depth, a
// sequence item, a sequence in a sequence, a map value, an interface, a
// Node scalar, and a map key.
type bsInner struct {
	Query string            `yaml:"query"`
	Meta  map[string]string `yaml:"meta,omitempty"`
	List  []string          `yaml:"list,omitempty"`
	Any   any               `yaml:"any"`
	Bytes []byte            `yaml:"bytes,omitempty,flow"`
}

type bsPacket struct {
	Header  map[string]string `yaml:"header"`
	Message any               `yaml:"message"`
}

type bsDoc struct {
	Version string            `yaml:"version"`
	Top     string            `yaml:"top"`
	Spec    map[string]any    `yaml:"spec"`
	Reqs    []bsPacket        `yaml:"requests"`
	Node    *yamlLib.Node     `yaml:"node"`
	Keys    map[string]string `yaml:"keys"`
	At      time.Time         `yaml:"at"`
}

type bsBack struct {
	Version string         `yaml:"version"`
	Top     string         `yaml:"top"`
	Spec    map[string]any `yaml:"spec"`
	Reqs    []struct {
		Header  map[string]string `yaml:"header"`
		Message bsInner           `yaml:"message"`
	} `yaml:"requests"`
	Node string            `yaml:"node"`
	Keys map[string]string `yaml:"keys"`
	At   time.Time         `yaml:"at"`
}

func bsDocOf(s string) bsDoc {
	return bsDoc{
		Version: "v", Top: s,
		Spec: map[string]any{"body": s, "nested": []any{map[string]any{"data": s, "type": "utf-8"}, s}},
		Reqs: []bsPacket{{Header: map[string]string{"h": s}, Message: &bsInner{Query: s, Meta: map[string]string{"k": s},
			List: []string{s, "x"}, Any: []any{[]any{s}}, Bytes: []byte{1, 2}}}},
		Node: &yamlLib.Node{Kind: yamlLib.ScalarNode, Tag: "!!str", Value: s},
		Keys: map[string]string{s: "v"},
		At:   time.Date(2026, 9, 30, 8, 42, 54, 313873046, time.UTC),
	}
}

// bsWrite writes v as InsertMock does: in one pass, or through EncodeQuoted
// when it holds a string a block scalar cannot carry.
func bsWrite(t *testing.T, v any) []byte {
	t.Helper()
	if NeedsQuoting(v) {
		n, err := EncodeQuoted(v)
		if err != nil {
			t.Fatalf("EncodeQuoted: %v", err)
		}
		v = n
	}
	var b bytes.Buffer
	enc := yamlLib.NewEncoder(&b)
	if err := enc.Encode(v); err != nil {
		t.Fatalf("encode: %v", err)
	}
	_ = enc.Close()
	return b.Bytes()
}

func bsReadsBack(t *testing.T, s string, text []byte) string {
	t.Helper()
	var back bsBack
	if err := yamlLib.Unmarshal(text, &back); err != nil {
		return "does not load: " + err.Error()
	}
	got := map[string]string{"top": back.Top, "node": back.Node, "key": ""}
	for k := range back.Keys {
		got["key"] = k
	}
	if b, ok := back.Spec["body"].(string); ok {
		got["body"] = b
	}
	if n, ok := back.Spec["nested"].([]any); ok && len(n) == 2 {
		m, _ := n[0].(map[string]any)
		got["nested.data"], _ = m["data"].(string)
		got["nested.item"], _ = n[1].(string)
	}
	if len(back.Reqs) == 1 {
		r := back.Reqs[0]
		got["header"], got["query"], got["meta"] = r.Header["h"], r.Message.Query, r.Message.Meta["k"]
		if len(r.Message.List) > 0 {
			got["list"] = r.Message.List[0]
		}
		if a, ok := r.Message.Any.([]any); ok && len(a) == 1 {
			if b, ok := a[0].([]any); ok && len(b) == 1 {
				got["any"], _ = b[0].(string)
			}
		}
		if !bytes.Equal(r.Message.Bytes, []byte{1, 2}) {
			return "the byte list reads back as " + string(r.Message.Bytes)
		}
	}
	for where, v := range got {
		if v != s {
			return where + " reads back as " + strings.ReplaceAll(v, "\n", `\n`)
		}
	}
	if !back.At.Equal(time.Date(2026, 9, 30, 8, 42, 54, 313873046, time.UTC)) {
		return "the timestamp reads back as " + back.At.String()
	}
	return ""
}

// Every string, wherever it sits in a value, reads back exactly: those a
// block scalar cannot carry double-quoted (EncodeQuoted), the rest written in
// one pass. yaml.v3's own literal block does not load, or loads another
// string, for 1 in 80 of these; models.YAMLBlockScalarUnsafe must name every
// one of them, or the one-pass write is not checked.
func TestEveryStringReadsBackWhereverItSits(t *testing.T) {
	t.Parallel()
	alpha := []string{"a", " ", "\t", "\n", "#", ":", "-", `"`, "'", "é", "\u2028", "\r", "|", "\u0085", "0", "\x00", "\x7f", "{", "&"}
	r := rand.New(rand.NewSource(7))
	seen := map[string]bool{}
	quoted := 0
	for len(seen) < 30000 {
		var sb strings.Builder
		for j, n := 0, 1+r.Intn(9); j < n; j++ {
			sb.WriteString(alpha[r.Intn(len(alpha))])
		}
		s := sb.String()
		if seen[s] {
			continue
		}
		seen[s] = true
		d := bsDocOf(s)
		if NeedsQuoting(d) {
			quoted++
		}
		if why := bsReadsBack(t, s, bsWrite(t, d)); why != "" {
			t.Fatalf("%q: %s", s, why)
		}
	}
	if quoted == 0 {
		t.Fatal("no string was written quoted: the test does not reach EncodeQuoted")
	}
	t.Logf("%d strings, %d of them written through EncodeQuoted", len(seen), quoted)
}

// A value with no string a block scalar cannot carry is not sent through
// EncodeQuoted; and EncodeQuoted, given one, writes what the one-pass write
// does: the same bytes, but for a ",flow" field, which it writes in block
// style, and a Node scalar left to choose its style, which it writes as a
// string value (the same values).
func TestEncodeQuotedWritesTheOnePassDocument(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"plain", "123", "yes", "1:20", "", "a: b", "- x", "x\ny", "x\n\ty\n", "tab\there", " lead", "trail ", "é✓", "null", "true", "0x1F", "~"} {
		d := bsDocOf(s)
		d.Reqs[0].Message.(*bsInner).Bytes = nil // no ",flow" field
		// A hand-built Node scalar left to choose its style is written as
		// a string value is ("yes" double-quoted), where the one-pass write
		// leaves "yes" plain: it reads back the same.
		d.Node = nil
		if NeedsQuoting(d) {
			t.Fatalf("%q: a value a block scalar can carry is sent through EncodeQuoted", s)
		}
		var direct bytes.Buffer
		if err := yamlLib.NewEncoder(&direct).Encode(d); err != nil {
			t.Fatal(err)
		}
		n, err := EncodeQuoted(d)
		if err != nil {
			t.Fatal(err)
		}
		var viaNode bytes.Buffer
		if err := yamlLib.NewEncoder(&viaNode).Encode(n); err != nil {
			t.Fatal(err)
		}
		if direct.String() != viaNode.String() {
			t.Fatalf("%q: EncodeQuoted wrote\n%s\nthe one-pass write:\n%s", s, viaNode.String(), direct.String())
		}
	}
}

// A value whose MarshalYAML returns the string, or a Node left to choose its
// style, is looked into; a Node already quoted is not taken as a block.
func TestNeedsQuotingLooksIntoMarshalersAndNodes(t *testing.T) {
	t.Parallel()
	bad := "\tx\ny"
	cases := []struct {
		v    any
		want bool
	}{
		{bsMarshaler{s: bad}, true},
		{&bsMarshaler{s: bad}, true},
		{bsMarshaler{s: "fine\ntoo"}, false},
		{bsText{s: bad}, true},
		{&yamlLib.Node{Kind: yamlLib.ScalarNode, Value: bad}, true},
		{&yamlLib.Node{Kind: yamlLib.ScalarNode, Value: bad, Style: yamlLib.DoubleQuotedStyle}, false},
		{&yamlLib.Node{Kind: yamlLib.SequenceNode, Content: []*yamlLib.Node{{Kind: yamlLib.ScalarNode, Value: bad, Style: yamlLib.LiteralStyle}}}, true},
		{map[string]int{bad: 1}, true},
		{struct {
			Skip string `yaml:"-"`
		}{bad}, false},
		{struct{ hidden string }{bad}, false},
		{[]byte(bad), false},
		{(*bsInner)(nil), false},
		{bsFails{}, false},
	}
	for i, c := range cases {
		if got := NeedsQuoting(c.v); got != c.want {
			t.Errorf("case %d (%T): NeedsQuoting = %v, want %v", i, c.v, got, c.want)
		}
	}
	// A type that holds itself.
	type self struct {
		S    string `yaml:"s"`
		Next *self  `yaml:"next"`
	}
	if !NeedsQuoting(&self{S: "ok", Next: &self{S: bad}}) {
		t.Error("a string two levels down a self-referring type is missed")
	}
}

type bsMarshaler struct{ s string }

func (m bsMarshaler) MarshalYAML() (any, error) { return map[string]string{"v": m.s}, nil }

type bsText struct{ s string }

func (m bsText) MarshalText() ([]byte, error) { return []byte(m.s), nil }

type bsFails struct{}

func (bsFails) MarshalYAML() (any, error) { panic("cannot") }

// EncodeNode is Node.Encode for what it could encode, and encodes what
// Node.Encode could not: it parsed back a block scalar that does not load.
func TestEncodeNodeEncodesWhatNodeEncodeCouldNot(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"\tleading tab\nx", "\n\thello", " a\nb"} {
		v := map[string]any{"list": []any{map[string]string{"q": s}}}
		var plain yamlLib.Node
		plainErr := plain.Encode(v)
		var n yamlLib.Node
		if err := EncodeNode(&n, v); err != nil {
			t.Fatalf("%q: EncodeNode: %v", s, err)
		}
		out, err := yamlLib.Marshal(&n)
		if err != nil {
			t.Fatal(err)
		}
		var back map[string][]map[string]string
		if err := yamlLib.Unmarshal(out, &back); err != nil || back["list"][0]["q"] != s {
			t.Fatalf("%q: read back %q (%v); Node.Encode said %v", s, back["list"][0]["q"], err, plainErr)
		}
	}
	// What Node.Encode can encode, EncodeNode encodes the same.
	v := map[string]any{"a": []any{"x\n\ty", 1, true, "123"}}
	var a, b yamlLib.Node
	if err := a.Encode(v); err != nil {
		t.Fatal(err)
	}
	if err := EncodeNode(&b, v); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatal("EncodeNode differs from Node.Encode on a value it can encode")
	}
}

func TestYAMLBlockScalarUnsafe(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]bool{
		"":                     false,
		"single line":          false,
		"\tsingle":             false,
		"SELECT\n\tid\nFROM t": false,
		"x\n\n\ty":             false,
		"\tleading tab\nx":     true,
		"\n\thello":            true,
		" leading space\nx":    true,
		"\n":                   true,
		"\u2028a\nb":           true,
		"\x80\n bad utf-8":     false,
		"<<":                   false,
	} {
		if got := models.YAMLBlockScalarUnsafe(s); got != want {
			t.Errorf("YAMLBlockScalarUnsafe(%q) = %v, want %v", s, got, want)
		}
	}
}

// TestMergeKeyScalarIsQuotedAndRoundTrips verifies that the literal string "<<"
// is recognized by NeedsQuoting and emitted as a double-quoted string (never
// plain << or !!merge <<) across EncodeNode, EncodeQuoted, MarshalDoc, and
// MarshalGeneric.
func TestMergeKeyScalarIsQuotedAndRoundTrips(t *testing.T) {
	t.Parallel()

	if !NeedsQuoting("<<") {
		t.Fatal(`NeedsQuoting("<<") = false, want true`)
	}
	if !NeedsQuoting(map[string]string{"<<": "v"}) {
		t.Fatal(`NeedsQuoting(map{"<<":"v"}) = false, want true`)
	}
	if !NeedsQuoting(&yamlLib.Node{Kind: yamlLib.ScalarNode, Tag: "!!merge", Value: "<<"}) {
		t.Fatal("NeedsQuoting on untagged !!merge << node = false, want true")
	}
	if NeedsQuoting(&yamlLib.Node{Kind: yamlLib.ScalarNode, Tag: "!!str", Value: "<<", Style: yamlLib.DoubleQuotedStyle}) {
		t.Fatal("NeedsQuoting on already double-quoted << node = true, want false")
	}

	m := map[string]string{"<<": "v", "k": "<<"}
	var node yamlLib.Node
	if err := EncodeNode(&node, m); err != nil {
		t.Fatalf("EncodeNode: %v", err)
	}
	out, err := yamlLib.Marshal(&node)
	if err != nil {
		t.Fatalf("Marshal node: %v", err)
	}
	if bytes.Contains(out, []byte("!!merge")) {
		t.Fatalf("EncodeNode output contains !!merge:\n%s", out)
	}
	var back map[string]string
	if err := yamlLib.Unmarshal(out, &back); err != nil {
		t.Fatalf("Unmarshal back: %v\n%s", err, out)
	}
	if !reflect.DeepEqual(back, m) {
		t.Fatalf("round-trip mismatch: got %#v, want %#v", back, m)
	}

	genOut, err := MarshalGeneric(FormatYAML, m)
	if err != nil {
		t.Fatalf("MarshalGeneric: %v", err)
	}
	if bytes.Contains(genOut, []byte("!!merge")) {
		t.Fatalf("MarshalGeneric output contains !!merge:\n%s", genOut)
	}
	var genBack map[string]string
	if err := UnmarshalGeneric(FormatYAML, genOut, &genBack); err != nil {
		t.Fatalf("UnmarshalGeneric: %v\n%s", err, genOut)
	}
	if !reflect.DeepEqual(genBack, m) {
		t.Fatalf("MarshalGeneric round-trip mismatch: got %#v, want %#v", genBack, m)
	}

	doc := &NetworkTrafficDoc{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "<<",
		Spec:    node,
	}
	docOut, err := MarshalDoc(FormatYAML, doc)
	if err != nil {
		t.Fatalf("MarshalDoc: %v", err)
	}
	if bytes.Contains(docOut, []byte("!!merge")) {
		t.Fatalf("MarshalDoc output contains !!merge:\n%s", docOut)
	}
	docBack, err := UnmarshalDoc(FormatYAML, docOut)
	if err != nil {
		t.Fatalf("UnmarshalDoc: %v\n%s", err, docOut)
	}
	if docBack.Name != "<<" {
		t.Fatalf("MarshalDoc round-trip Name = %q, want \"<<\"", docBack.Name)
	}
}

// TestEncodeQuotedAndMarshalDocFixNodeEncodeMergeAndValueKeys verifies that a
// yaml.Node already built via yaml.Node.Encode (the exact pattern used by
// enterprise MockYAMLMapper encoders, which holds "<<" as a !!merge scalar and
// "=" as a plain YAML 1.1 value key) is rewritten cleanly by EncodeQuoted,
// MarshalDoc, and EncodeDocTo with zero !!merge tags and quoted "=" scalars.
func TestEncodeQuotedAndMarshalDocFixNodeEncodeMergeAndValueKeys(t *testing.T) {
	t.Parallel()

	var spec yamlLib.Node
	if err := spec.Encode(map[string]any{"<<": "v", "k": "<<", "=": "w", "eq": "="}); err != nil {
		t.Fatalf("spec.Encode: %v", err)
	}
	if !NeedsQuoting(&spec) {
		t.Fatal("NeedsQuoting(Node.Encode spec with << and =) = false, want true")
	}

	q, err := EncodeQuoted(&spec)
	if err != nil {
		t.Fatalf("EncodeQuoted: %v", err)
	}
	out, err := yamlLib.Marshal(q)
	if err != nil {
		t.Fatalf("Marshal(EncodeQuoted): %v", err)
	}
	if bytes.Contains(out, []byte("!!merge")) || bytes.Contains(out, []byte("!!str")) {
		t.Fatalf("EncodeQuoted left explicit tag in Node.Encode spec:\n%s", out)
	}
	if !bytes.Contains(out, []byte(`"="`)) {
		t.Fatalf("EncodeQuoted left '=' unquoted:\n%s", out)
	}

	doc := &NetworkTrafficDoc{Version: models.GetVersion(), Kind: "Redis", Name: "mock-0", Spec: spec}
	docOut, err := MarshalDoc(FormatYAML, doc)
	if err != nil {
		t.Fatalf("MarshalDoc: %v", err)
	}
	if bytes.Contains(docOut, []byte("!!merge")) {
		t.Fatalf("MarshalDoc left !!merge:\n%s", docOut)
	}
	var streamed bytes.Buffer
	if err := EncodeDocTo(&streamed, FormatYAML, doc); err != nil {
		t.Fatalf("EncodeDocTo: %v", err)
	}
	if bytes.Contains(streamed.Bytes(), []byte("!!merge")) {
		t.Fatalf("EncodeDocTo left !!merge:\n%s", streamed.String())
	}

	back, err := UnmarshalDoc(FormatYAML, docOut)
	if err != nil {
		t.Fatalf("UnmarshalDoc: %v\n%s", err, docOut)
	}
	var decoded map[string]any
	if err := back.Spec.Decode(&decoded); err != nil {
		t.Fatalf("Spec.Decode: %v\n%s", err, docOut)
	}
	if decoded["<<"] != "v" || decoded["k"] != "<<" || decoded["="] != "w" || decoded["eq"] != "=" {
		t.Fatalf("decoded mismatch: %#v", decoded)
	}
}

// TestYAMLValueKeyEqualsIsQuoted verifies that "=" is double-quoted by
// MarshalGeneric so YAML 1.1 parsers (such as PyYAML safe_load) load it without
// ConstructorError for tag:yaml.org,2002:value.
func TestYAMLValueKeyEqualsIsQuoted(t *testing.T) {
	t.Parallel()

	if !NeedsQuoting("=") {
		t.Fatal(`NeedsQuoting("=") = false, want true`)
	}
	out, err := MarshalGeneric(FormatYAML, map[string]string{"k": "=", "=": "v"})
	if err != nil {
		t.Fatalf("MarshalGeneric: %v", err)
	}
	if !bytes.Contains(out, []byte(`"=": v`)) || !bytes.Contains(out, []byte(`k: "="`)) {
		t.Fatalf("expected '=' to be double-quoted, got:\n%s", out)
	}
}

// TestQuotingScanAvoidsExtraMarshalYAML verifies that NeedsQuoting scans
// models.HTTPResp and models.MappedTestCase without triggering extra
// MarshalYAML work, while still detecting headers/fields that need quoting.
func TestQuotingScanAvoidsExtraMarshalYAML(t *testing.T) {
	resp := models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       "<<", // handled directly by HTTPResp.MarshalYAML
	}
	if NeedsQuoting(&resp) {
		t.Fatal("NeedsQuoting(&HTTPResp{Body: \"<<\"}) = true, want false (HTTPResp.MarshalYAML quotes Body itself)")
	}
	raw, err := MarshalGeneric(FormatYAML, &resp)
	if err != nil {
		t.Fatalf("MarshalGeneric(&resp): %v", err)
	}
	if bytes.Contains(raw, []byte("!!merge")) {
		t.Fatalf("HTTPResp body emitted !!merge:\n%s", raw)
	}

	respHdr := models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"<<": "v"},
		Body:       "ok",
	}
	if !NeedsQuoting(&respHdr) {
		t.Fatal("NeedsQuoting(&HTTPResp{Header: {\"<<\": \"v\"}}) = false, want true")
	}

	respStatus := models.HTTPResp{StatusCode: 200, StatusMessage: "<<"}
	if !NeedsQuoting(&respStatus) {
		t.Fatal("NeedsQuoting(&HTTPResp{StatusMessage: \"<<\"}) = false, want true")
	}
	respBinary := models.HTTPResp{StatusCode: 200, Binary: "="}
	if !NeedsQuoting(&respBinary) {
		t.Fatal("NeedsQuoting(&HTTPResp{Binary: \"=\"}) = false, want true")
	}
	respLineLen := models.HTTPResp{
		StatusCode:        200,
		HeaderLineLengths: models.HeaderLineLengths{"<<": {1, 2}},
	}
	if !NeedsQuoting(&respLineLen) {
		t.Fatal("NeedsQuoting(&HTTPResp{HeaderLineLengths: {\"<<\": {1, 2}}}) = false, want true")
	}
	rawLL, err := MarshalGeneric(FormatYAML, &respLineLen)
	if err != nil {
		t.Fatalf("MarshalGeneric(&respLineLen): %v", err)
	}
	if bytes.Contains(rawLL, []byte("!!merge")) {
		t.Fatalf("HeaderLineLengths emitted !!merge:\n%s", rawLL)
	}
	var roundTripLL models.HTTPResp
	if err := UnmarshalGeneric(FormatYAML, rawLL, &roundTripLL); err != nil {
		t.Fatalf("UnmarshalGeneric(&respLineLen): %v\nyaml:\n%s", err, rawLL)
	}
	if len(roundTripLL.HeaderLineLengths["<<"]) != 2 {
		t.Fatalf("HeaderLineLengths[\"<<\"] = %v, want [1 2]", roundTripLL.HeaderLineLengths["<<"])
	}

	tcClean := models.MappedTestCase{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-0"}}}
	if NeedsQuoting(&tcClean) {
		t.Fatal("NeedsQuoting(clean MappedTestCase) = true, want false")
	}
	tcBad := models.MappedTestCase{ID: "test-1", Mocks: []models.MockEntry{{Name: "<<"}}}
	if !NeedsQuoting(&tcBad) {
		t.Fatal("NeedsQuoting(MappedTestCase with << mock name) = false, want true")
	}
}
