package models

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// bsonAlwaysWrittenGolden lists, for the models Keploy's servers store in
// MongoDB (a test case, a mock, a test report), every BSON key the Go driver
// writes with an empty value, as its default encoder does (no OmitZeroStruct,
// no UseJSONStructTags): a field with no bson tag, one whose bson tag has no
// omitempty, or a struct-valued one with omitempty whose type has no IsZero
// on its value (the driver omits no other struct). An inlined field whose key
// a field outside it also has is not written: the outer one is. A key under a pointer, slice or
// map is written only when that holds a value, and then even when empty. A
// type with its own MarshalBSON is listed by the struct it writes through
// (bsonWriteShapes). Not covered: a payload held in an interface field (a
// mongo, MySQL or Postgres message, a cell value, an assertion), whose type
// the field does not name. Set KEPLOY_UPDATE_BSON_GOLDEN=1 to rewrite it.
const bsonAlwaysWrittenGolden = "testdata/bson_always_written_keys.txt"

// bsonWriteShapes maps each stored type that encodes itself (MarshalBSON) to
// the struct its MarshalBSON writes: the walk lists that struct's keys, which
// are what reaches the database.
var bsonWriteShapes = map[reflect.Type]reflect.Type{
	reflect.TypeFor[HTTPReq]():  reflect.TypeFor[httpReqBSON](),
	reflect.TypeFor[HTTPResp](): reflect.TypeFor[httpRespBSON](),
	reflect.TypeFor[GrpcReq]():  reflect.TypeFor[grpcReqBSON](),
	reflect.TypeFor[GrpcResp](): reflect.TypeFor[grpcRespBSON](),
}

// TestStoredModelsWriteNoNewEmptyBSONKey fails when a field added to a stored
// model would be written to MongoDB with its empty value. A json/yaml
// omitempty tag does not reach BSON: the driver writes a field without a bson
// tag under its lower-cased name, empty or not, so every stored document of
// every user gains the key. That changes what a server writes, so its
// recorded database calls stop matching on replay, and adds a key to each
// stored test case, mock and report.
func TestStoredModelsWriteNoNewEmptyBSONKey(t *testing.T) {
	got, unmapped := bsonAlwaysWrittenKeys(TestCase{}, Mock{}, TestReport{})
	for _, u := range unmapped {
		t.Errorf("%s encodes itself (MarshalBSON): add the struct its MarshalBSON writes to bsonWriteShapes, "+
			"so the keys it stores are checked", u)
	}
	if os.Getenv("KEPLOY_UPDATE_BSON_GOLDEN") == "1" {
		if err := os.WriteFile(bsonAlwaysWrittenGolden, []byte(strings.Join(got, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(filepath.Clean(bsonAlwaysWrittenGolden))
	if err != nil {
		t.Fatalf("read %s: %v", bsonAlwaysWrittenGolden, err)
	}
	want := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		want[l] = true
	}
	have := map[string]bool{}
	for _, k := range got {
		have[k] = true
		if !want[k] {
			t.Errorf("%s is written to MongoDB with its empty value: give the field a bson tag with omitempty "+
				"(its key unchanged: the field name lower-cased, as the driver names it), and for a struct-valued "+
				"field a pointer or an IsZero method; for a type in bsonWriteShapes, tag the field of the struct "+
				"its MarshalBSON writes", k)
		}
	}
	for k := range want {
		if !have[k] {
			t.Errorf("%s is no longer written to MongoDB with its empty value, which changes every stored "+
				"document's shape: if that is meant, rewrite %s with KEPLOY_UPDATE_BSON_GOLDEN=1", k, bsonAlwaysWrittenGolden)
		}
	}
}

// bsonAlwaysWrittenKeys walks the BSON shape of each root as the Go driver
// encodes it and returns, sorted, "path (Struct.Field)" for every key it
// writes with an empty value, and the stored types that encode themselves
// without an entry in bsonWriteShapes.
func bsonAlwaysWrittenKeys(roots ...any) (keys, unmapped []string) {
	marshaler := reflect.TypeFor[bson.Marshaler]()
	zeroer := reflect.TypeFor[interface{ IsZero() bool }]()
	out := map[string]bool{}
	missing := map[string]bool{}
	onPath := map[reflect.Type]bool{}
	var walk func(t reflect.Type, path string, shadowed map[string]bool)
	walk = func(t reflect.Type, path string, shadowed map[string]bool) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || !strings.HasPrefix(t.PkgPath(), "go.keploy.io/") {
			return
		}
		if t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler) {
			shape, ok := bsonWriteShapes[t]
			if !ok {
				missing[fmt.Sprintf("%s (%s)", path, t)] = true
				return
			}
			t = shape
		}
		if onPath[t] {
			return
		}
		onPath[t] = true
		defer delete(onPath, t)
		type field struct {
			f            reflect.StructField
			key          string
			inline, omit bool
		}
		var fields []field
		own := map[string]bool{}
		for k := range shadowed {
			own[k] = true
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("bson")
			if tag == "-" {
				continue
			}
			parts := strings.Split(tag, ",")
			fd := field{f: f, key: parts[0]}
			if fd.key == "" {
				fd.key = strings.ToLower(f.Name)
			}
			for _, p := range parts[1:] {
				switch p {
				case "inline":
					fd.inline = true
				case "omitempty":
					fd.omit = true
				}
			}
			// The driver omits a struct value only through its value's IsZero.
			if fd.omit && f.Type.Kind() == reflect.Struct && !f.Type.Implements(zeroer) {
				fd.omit = false
			}
			if !fd.inline {
				own[fd.key] = true
			}
			fields = append(fields, fd)
		}
		for _, fd := range fields {
			if fd.inline {
				// Its fields sit beside this struct's own: a key both have is
				// written from the field outside.
				walk(fd.f.Type, path, own)
				continue
			}
			if shadowed[fd.key] {
				continue
			}
			p := path + "." + fd.key
			if !fd.omit {
				out[fmt.Sprintf("%s (%s.%s)", p, t.Name(), fd.f.Name)] = true
			}
			walk(fd.f.Type, p, nil)
		}
	}
	for _, r := range roots {
		t := reflect.TypeOf(r)
		walk(t, t.Name(), nil)
	}
	for k := range out {
		keys = append(keys, k)
	}
	for k := range missing {
		unmapped = append(unmapped, k)
	}
	sort.Strings(keys)
	sort.Strings(unmapped)
	return keys, unmapped
}
