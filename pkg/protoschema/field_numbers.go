package protoschema

import (
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// MaxFieldNumberPaths bounds how many field-number paths FieldNamesOf reads,
// maxFieldNumberSegments how many fields deep each may go, and
// MaxFieldNamesBytes the bytes of names and numbers it returns: the paths come
// from a test's noise, and what FieldNamesOf returns is stored in its report.
const (
	MaxFieldNumberPaths    = 1000
	maxFieldNumberSegments = 100
	MaxFieldNamesBytes     = 64 << 10
)

// FieldNamesOf names each dotted field-number path ("2.1", as keploy's noise
// and the recorded body write a field) with md's schema: it maps the path of
// proto field names ("lines.sku") to the number path, for every prefix of it
// the schema defines. A number the schema does not define is named "#<number>"
// (as Decoded.JSON writes it) and ends the path, as does a map (its entries
// are keyed by value) or a type whose JSON is not its fields
// (JSONIsNotItsFields: a Struct is the data it holds): keploy reads no noise
// inside them. It reads inside every other message, a Timestamp's seconds
// ("5.1") included, as keploy's matcher and noise learner do. A number is read
// in any spelling Atoi reads, as the matcher reads it, and named by its one
// spelling ("05" as "5"); a path that is not all numbers is skipped.
//
// The schema alone is read, never a message, and the work is bounded as the
// result is: at most MaxFieldNumberPaths paths, each at most 100 fields deep,
// are read; a field reached before is looked up, not named again; and naming
// stops before the result would pass MaxFieldNamesBytes of names and numbers
// (a recursive message with long field names would otherwise store every
// prefix of every path). nil when none names a field.
func FieldNamesOf(md protoreflect.MessageDescriptor, numberPaths []string) map[string]string {
	if md == nil {
		return nil
	}
	// The paths' fields as a tree: each node a field reached by a number path,
	// named once. A path walks the nodes already named and names only the
	// ones it adds, so repeated or shared prefixes cost a lookup each, and
	// every node added is a name stored, within the budget.
	type node struct {
		names, numbers string
		md             protoreflect.MessageDescriptor // nil once the path can go no deeper
	}
	type edge struct {
		parent int
		number int
	}
	nodes := []node{{md: md}}
	children := map[edge]int{}
	out := map[string]string{}
	size := 0
	nums := make([]int, 0, maxFieldNumberSegments)
	for i, p := range numberPaths {
		if i == MaxFieldNumberPaths {
			break
		}
		segs := strings.SplitN(p, ".", maxFieldNumberSegments+1)
		if len(segs) > maxFieldNumberSegments {
			// Named only to its first 100 fields, yet a number path only
			// if all of it is numbers, as the matcher reads it.
			if !allNumbers(segs[maxFieldNumberSegments]) {
				continue
			}
			segs = segs[:maxFieldNumberSegments]
		}
		nums = nums[:0]
		for _, s := range segs {
			// Any spelling Atoi reads ("05", "+5"), as keploy's matcher
			// reads a number path; named by its one spelling ("5").
			n, err := strconv.Atoi(s)
			if err != nil || n <= 0 {
				nums = nil
				break
			}
			nums = append(nums, n)
		}
		at := 0
		for _, n := range nums {
			if c, ok := children[edge{at, n}]; ok {
				at = c
				continue
			}
			parent := nodes[at]
			if parent.md == nil {
				break
			}
			sep := ""
			if at != 0 {
				sep = "."
			}
			child := node{numbers: parent.numbers + sep + strconv.Itoa(n)}
			var fd protoreflect.FieldDescriptor
			if n <= int(protowire.MaxValidNumber) {
				fd = parent.md.Fields().ByNumber(protoreflect.FieldNumber(n))
			}
			if fd == nil {
				child.names = parent.names + sep + "#" + strconv.Itoa(n)
			} else {
				child.names = parent.names + sep + string(fd.Name())
				if fd.Message() != nil && !fd.IsMap() && !JSONIsNotItsFields(fd.Message().FullName()) {
					child.md = fd.Message()
				}
			}
			if size+len(child.names)+len(child.numbers) > MaxFieldNamesBytes {
				return nilIfEmpty(out)
			}
			size += len(child.names) + len(child.numbers)
			out[child.names] = child.numbers
			nodes = append(nodes, child)
			children[edge{at, n}] = len(nodes) - 1
			at = len(nodes) - 1
			if child.md == nil {
				break
			}
		}
	}
	return nilIfEmpty(out)
}

// allNumbers says whether each of p's dotted segments is a field number, in
// any spelling Atoi reads.
func allNumbers(p string) bool {
	for {
		seg, rest, more := strings.Cut(p, ".")
		if n, err := strconv.Atoi(seg); err != nil || n <= 0 {
			return false
		}
		if !more {
			return true
		}
		p = rest
	}
}

func nilIfEmpty(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}

// jsonIsNotItsFields are the well-known types whose JSON form is not their
// fields: a Struct is an object of its keys, a Value any JSON value, a
// ListValue an array, an Any its packed message plus "@type".
var jsonIsNotItsFields = map[protoreflect.FullName]bool{
	"google.protobuf.Struct":    true,
	"google.protobuf.Value":     true,
	"google.protobuf.ListValue": true,
	"google.protobuf.Any":       true,
}

// JSONIsNotItsFields says whether a message type's JSON form is not its fields
// (jsonIsNotItsFields): a noise path names such a field whole and cannot step
// past it.
func JSONIsNotItsFields(name protoreflect.FullName) bool { return jsonIsNotItsFields[name] }
