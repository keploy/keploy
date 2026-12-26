// Package protobuf reads, compares and grades protobuf messages with no
// schema, whatever carried them: a gRPC message, an HTTP body. It works on the
// message's protoscope text ("1: 150", "2: {\"abc\"}") and names a field by its
// field-number path ("5.9"), as body noise does. What a protocol adds around
// the message (gRPC's compression flag, length and trailers) is its matcher's.
package protobuf

import (
	"mime"
	"sort"
	"strings"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
)

// Decode is the protoscope text of a message's bytes, which the rest of this
// package reads. ok is false for bytes that are not wholly fields, which are
// no message, or are too large or deep to read.
func Decode(raw string) (text string, ok bool) {
	text = protoscope.Write([]byte(raw), protoscope.WriterOptions{})
	_, ok = Fields(text)
	return text, ok
}

// IsMediaType reports whether an HTTP Content-Type names one protobuf message.
// A stream of them (a delimited parameter) is not one.
func IsMediaType(contentType string) bool {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || strings.EqualFold(params["delimited"], "true") || strings.EqualFold(params["encoding"], "delimited") {
		return false
	}
	switch mt {
	case "application/x-protobuf", "application/protobuf", "application/vnd.google.protobuf", "application/proto":
		return true
	}
	return strings.HasPrefix(mt, "application/") && strings.HasSuffix(mt, "+proto")
}

// Comparison is two messages compared.
type Comparison struct {
	Equal bool
	// Reordered says only the order of a repeated field's elements differs.
	Reordered bool
	// Expected and Actual are the messages as compared: noise taken out,
	// canonicalized.
	Expected, Actual string
	// InvalidNoise are the noise entries whose pattern does not compile, which
	// ignore nothing.
	InvalidNoise []string

	ignoreOrdering bool
}

// Compare compares two messages' protoscope text.
//
// Noise first: a field named by its field-number path (body: ["8.2.1"]) is
// taken out of both sides, so a timestamp or a generated id can be denoised
// without proto files -- the only way an in-cluster replay, which has none,
// ever can.
//
// Then order, as the user configured it (ignoreOrdering, already resolved: the
// proven switch always keeps it): different fields compare in any order, a
// repeated field's elements in order unless order is ignored. A reorder alone
// is then said as one.
func Compare(expected, actual string, bodyNoise map[string][]string, ignoreOrdering bool, ord Order) Comparison {
	c := Comparison{ignoreOrdering: ignoreOrdering}
	keepOrder := !ignoreOrdering
	exp, invalid := StripNoise(expected, bodyNoise)
	act := exp
	if actual != expected {
		act, _ = StripNoise(actual, bodyNoise)
	}
	c.InvalidNoise = invalid
	if exp == act {
		// Equal texts canonicalize to equal texts: once, and both sides share
		// the one string, so an equal message holds one copy, not two.
		c.Expected = CanonicalizeSame(exp, keepOrder, ord)
		c.Actual, c.Equal = c.Expected, true
		return c
	}
	c.Expected, c.Actual = CanonicalizePair(exp, act, keepOrder, ord)
	c.Equal = c.Expected == c.Actual
	c.Reordered = !c.Equal && keepOrder && CanonicalizeTopLevelBlocks(exp) == CanonicalizeTopLevelBlocks(act)
	return c
}

// Grade grades the difference field by field, nil when there is none or it has
// no such reading. A reorder alone keeps the schema and the values.
func (c Comparison) Grade() *models.FailureAssessment {
	if c.Reordered {
		return &models.FailureAssessment{Category: []models.FailureCategory{models.SchemaUnchanged}, Risk: models.Medium,
			Reasons: []string{"A repeated field's elements came back in another order."}}
	}
	assess, _ := Assess(c.Expected, c.Actual)
	return assess
}

// FieldDiff is which fields differ, nil when none does. bodyNoise is the noise
// the messages were compared with, and caseNoise the test case's own as
// written: a field one of their patterns holds to a value is never offered as
// noise, which would overrule the pattern its author wrote.
func (c Comparison) FieldDiff(bodyNoise, caseNoise map[string][]string) *models.FieldDiff {
	if c.Equal {
		return nil
	}
	d := &models.FieldDiff{Reordered: c.Reordered}
	if a, ok := Assess(c.Expected, c.Actual); ok {
		d.Changed, d.Added, d.Removed, d.TypeChanged = a.ValueChanges, a.AddedFields, a.RemovedFields, a.TypeChanges
	}
	if len(UnplacedNoise(caseNoise)) > 0 {
		return d
	}
	guards := NoiseGuards(bodyNoise, caseNoise, nil)
	paths, _ := NoisePaths(c.Expected, c.Actual, c.ignoreOrdering)
	for _, p := range paths {
		if GuardingEntry(p, guards) == "" {
			d.Learnable = append(d.Learnable, p)
		}
	}
	return d
}

// GuardingEntry is the field-number path of the field a pattern noise entry
// holds (BodyResult.NoiseGuards) that guards the field at path: the field
// itself, one it lies in, or one inside it. "" if none. An entry learned at
// path would excuse any value there, so it would overrule the pattern
// whichever way round the two nest.
func GuardingEntry(path string, held map[string]models.NoiseGuard) string {
	guards := make([]string, 0, len(held))
	for g := range held {
		if g == path || strings.HasPrefix(path, g+".") || strings.HasPrefix(g, path+".") {
			guards = append(guards, g)
		}
	}
	if len(guards) == 0 {
		return ""
	}
	sort.Strings(guards)
	return guards[0]
}
