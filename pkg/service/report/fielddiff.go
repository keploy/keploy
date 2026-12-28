package report

import (
	"fmt"
	"slices"
	"strings"

	"go.keploy.io/server/v3/pkg/matcher/protobuf"
	"go.keploy.io/server/v3/pkg/models"
)

// maxFieldDiffTests bounds the tests renderFieldDiffs names.
const maxFieldDiffTests = 20

// passedWithFieldDiff reports whether t passed with a protobuf difference.
func passedWithFieldDiff(t models.TestResult) bool {
	return t.Status == models.TestStatusPassed && t.Result.FieldDiff() != nil
}

// fieldDiffLine is the line said under a test whose protobuf response differs
// though the test does not fail on it, "" for any other.
func fieldDiffLine(t models.TestResult) string {
	if d := t.Result.FieldDiff(); d != nil {
		return "  protobuf response: " + d.String() + "\n"
	}
	return ""
}

// renderFieldDiffs lists the tests that passed with a protobuf difference, ""
// for none.
func renderFieldDiffs(tests []models.TestResult) string {
	var sb strings.Builder
	n, changed := 0, false
	for _, t := range tests {
		if !passedWithFieldDiff(t) {
			continue
		}
		d := t.Result.FieldDiff()
		changed = changed || !d.RecordingDamaged
		if n++; n <= maxFieldDiffTests {
			fmt.Fprintf(&sb, "  %s: %s\n", t.TestCaseID, d)
		}
	}
	if n == 0 {
		return ""
	}
	if n > maxFieldDiffTests {
		fmt.Fprintf(&sb, "  ... and %d more\n", n-maxFieldDiffTests)
	}
	if changed {
		sb.WriteString("Mark a field that changes on every run as noise (body: [\"2.2\"]). To fail a test on a changed value, use --compare-all.\n")
	}
	return fmt.Sprintf("\n%d test(s) passed with a protobuf response that is not the recorded one:\n%s", n, sb.String())
}

// readable is t with its protobuf bodies as text a report can show: the report's
// own, and one it has none for (an older keploy's, a large one) decoded here.
func readable(t models.TestResult) models.TestResult {
	t.Result.BodyResult = slices.Clone(t.Result.BodyResult)
	for i, b := range t.Result.BodyResult {
		t.Result.BodyResult[i] = readableBody(b)
	}
	return t.WithProtobufText()
}

// readableBody is b with its bodies as text a report can show.
func readableBody(b models.BodyResult) models.BodyResult {
	if b.Type != models.Protobuf {
		return b
	}
	if exp, ok := protobuf.Decode(b.Expected); ok {
		b.Expected = exp
	}
	if act, ok := protobuf.Decode(b.Actual); ok {
		b.Actual = act
	}
	return b
}
