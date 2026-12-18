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
