package matcher

import (
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// An array's elements share one "[]" path, so the path maps used to keep only
// the last element's value: an earlier element could change while the last
// stayed the same, leaving ValueChanges empty beside an added field (which
// additive auto-pass trusts) and reporting only "Schema and values are
// identical" when the array merely lost elements.
func TestComputeFailureAssessmentJSON_FoldedArrayElementsAreCompared(t *testing.T) {
	for _, c := range []struct {
		name                string
		exp, act            string
		wantRisk            models.RiskLevel
		wantAdded           []string
		wantValue, wantType []string
		wantReason          string
		rejectReason        string
	}{
		{
			name:         "earlier element changed beside an added field",
			exp:          `{"items":["a","b"],"x":1}`,
			act:          `{"items":["z","b"],"x":1,"newField":2}`,
			wantRisk:     models.Medium,
			wantAdded:    []string{"newField"},
			wantValue:    []string{"items[]"},
			wantReason:   "new fields plus value changes on existing fields",
			rejectReason: "only new fields added",
		},
		{
			name:         "earlier element changed with no schema change",
			exp:          `{"items":["a","b"]}`,
			act:          `{"items":["z","b"]}`,
			wantRisk:     models.Medium,
			wantValue:    []string{"items[]"},
			wantReason:   "only values changed",
			rejectReason: "only new fields added",
		},
		{
			name:         "elements dropped while the last is kept",
			exp:          `{"items":["a","b","c"]}`,
			act:          `{"items":["c"]}`,
			wantRisk:     models.Medium,
			wantValue:    []string{"items[]"},
			wantReason:   "An array no longer holds what it held",
			rejectReason: "Schema and values are identical",
		},
		{
			name:       "earlier element changed type while the last keeps its type",
			exp:        `{"v":[1,"s",1]}`,
			act:        `{"v":["s",1,1]}`,
			wantRisk:   models.High,
			wantType:   []string{"v[]"},
			wantReason: "Type changes at: v[]",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, err := ComputeFailureAssessmentJSON(c.exp, c.act, nil, false)
			if err != nil || a == nil {
				t.Fatalf("assessment: %+v, %v", a, err)
			}
			if a.Risk != c.wantRisk {
				t.Errorf("risk %s, want %s (reasons %q)", a.Risk, c.wantRisk, a.Reasons)
			}
			if !slices.Equal(a.AddedFields, c.wantAdded) {
				t.Errorf("added %v, want %v", a.AddedFields, c.wantAdded)
			}
			if !slices.Equal(a.ValueChanges, c.wantValue) {
				t.Errorf("value changes %v, want %v", a.ValueChanges, c.wantValue)
			}
			if !slices.Equal(a.TypeChanges, c.wantType) {
				t.Errorf("type changes %v, want %v", a.TypeChanges, c.wantType)
			}
			reasons := strings.Join(a.Reasons, " ")
			if c.wantReason != "" && !strings.Contains(reasons, c.wantReason) {
				t.Errorf("reasons %q do not say %q", a.Reasons, c.wantReason)
			}
			if c.rejectReason != "" && strings.Contains(reasons, c.rejectReason) {
				t.Errorf("reasons %q still say %q", a.Reasons, c.rejectReason)
			}
		})
	}
}

func TestJSONFieldDiffsAndChangedPaths_CompareFoldedArrayElements(t *testing.T) {
	const exp, act = `{"items":["a","b"]}`, `{"items":["z","b"]}`

	diffs := JSONFieldDiffs(exp, act, nil, "body.", 0)
	if len(diffs) != 1 || diffs[0].Path != "body.items[]" || diffs[0].Kind != models.DiffKindValueChanged ||
		diffs[0].Expected != "a" || diffs[0].Actual != "z" {
		t.Fatalf("field diffs = %+v, want one value change at body.items[] from a to z", diffs)
	}
	if got := ChangedJSONFieldPaths(exp, act, nil, nil, false, nil); !slices.Equal(got, []string{"items[]"}) {
		t.Fatalf("changed paths = %v, want [items[]]", got)
	}
	if n := CountJSONFieldDiffs(CollectJSONFields(parseDoc(t, exp), nil), CollectJSONFields(parseDoc(t, act), nil)); n != len(diffs) {
		t.Fatalf("CountJSONFieldDiffs = %d, JSONFieldDiffs = %d", n, len(diffs))
	}
}

// An order-insensitive reorder is the same document: the folded path maps see
// a different last element, but containment says nothing changed, and there
// are no added fields to make it an additive schema change.
func TestComputeFailureAssessmentJSON_ReorderedArrayWithNoAdditionIsIdentical(t *testing.T) {
	a, err := ComputeFailureAssessmentJSON(`{"items":[1,2]}`, `{"items":[2,1]}`, nil, true)
	if err != nil || a == nil {
		t.Fatalf("assessment: %+v, %v", a, err)
	}
	if a.Risk != models.None || !slices.Equal(a.Category, []models.FailureCategory{models.SchemaUnchanged}) ||
		!slices.Equal(a.Reasons, []string{"Schema and values are identical."}) {
		t.Fatalf("assessment = %+v, want SchemaUnchanged/None identical", a)
	}
}

// A field added to one array element is no added path when another element
// already has it: it shows only as a folded value change. Containment still
// holds (the answer is the recording plus members), so this keeps main's
// additive grade, but it must never be graded identical: the body failed.
func TestComputeFailureAssessmentJSON_FoldedElementAdditionIsNotIdentical(t *testing.T) {
	const exp, act = `{"v":[{"a":1,"b":3},{"a":2}]}`, `{"v":[{"a":1,"b":3},{"a":2,"b":9}]}`
	a, err := ComputeFailureAssessmentJSON(exp, act, nil, false)
	if err != nil || a == nil {
		t.Fatalf("assessment: %+v, %v", a, err)
	}
	if a.Risk != models.Low || !slices.Equal(a.Category, []models.FailureCategory{models.SchemaAdded}) {
		t.Fatalf("assessment = %+v, want SchemaAdded/Low as main", a)
	}
	if reasons := strings.Join(a.Reasons, " "); strings.Contains(reasons, "identical") {
		t.Fatalf("reasons %q claim the documents are identical", a.Reasons)
	}
}

// With ordering ignored, a reordered array is not retyped: the folded
// sequences compare as multisets, so only the field that really changed (s)
// is reported, as on main.
func TestComputeFailureAssessmentJSON_ReorderedArrayIsNotATypeChange(t *testing.T) {
	const exp, act = `{"v":[{"n":null},{"n":"b"},{"n":"x"}],"s":"ok"}`, `{"v":[{"n":"b"},{"n":null},{"n":"x"}],"s":"bad"}`
	a, err := ComputeFailureAssessmentJSON(exp, act, nil, true)
	if err != nil || a == nil {
		t.Fatalf("assessment: %+v, %v", a, err)
	}
	if a.Risk != models.Medium || len(a.TypeChanges) != 0 || !slices.Equal(a.ValueChanges, []string{"s"}) ||
		!slices.Equal(a.Category, []models.FailureCategory{models.SchemaUnchanged}) {
		t.Fatalf("assessment = %+v, want SchemaUnchanged/Medium with only s changed", a)
	}
}

// A redacted recorded value in an earlier array element excuses a changed
// folded path, even when the last element agrees, but an unredacted one that
// changed still reports it.
func TestChangedJSONFieldPaths_RedactedEarlierElement(t *testing.T) {
	redacted := func(v string) bool { return v == "<REDACTED>" }
	if got := ChangedJSONFieldPaths(`{"t":["<REDACTED>","pub"]}`, `{"t":["secret","pub"]}`, nil, nil, false, redacted); got != nil {
		t.Fatalf("changed %v; want none", got)
	}
	if got := ChangedJSONFieldPaths(`{"t":["<REDACTED>","pub"]}`, `{"t":["secret","other"]}`, nil, nil, false, redacted); !slices.Equal(got, []string{"t[]"}) {
		t.Fatalf("changed %v; want [t[]]", got)
	}
	// A redacted later element must not hide an unredacted change in an
	// earlier one: a -> b is a real change, t[] stays.
	if got := ChangedJSONFieldPaths(`{"t":["a","<REDACTED>"]}`, `{"t":["b","secret"]}`, nil, nil, false, redacted); !slices.Equal(got, []string{"t[]"}) {
		t.Fatalf("changed %v; want [t[]]", got)
	}
}

// A folded path with no element on one side says so instead of showing an
// empty-string value.
func TestJSONFieldDiffs_MissingFoldedElement(t *testing.T) {
	diffs := JSONFieldDiffs(`{"ids":[1,2]}`, `{"ids":[1,2,2]}`, nil, "body.", 0)
	if len(diffs) != 1 || diffs[0].Path != "body.ids[]" || diffs[0].Expected != missingElement || diffs[0].Actual != "2" {
		t.Fatalf("field diffs = %+v, want one value change at body.ids[] expected %q actual 2", diffs, missingElement)
	}
}
