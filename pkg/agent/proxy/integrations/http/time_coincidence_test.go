package http

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

type timedSourcesVarDb struct {
	*varDb
	timeForm bool
	sources  map[string][]models.DeclaredSource
}

func (d timedSourcesVarDb) TimeForm() bool { return d.timeForm }
func (d timedSourcesVarDb) SourcesOf(mock string) []models.DeclaredSource {
	return d.sources[mock]
}

// TestVariables_TwoDistinctCreatedAtValuesCoincideUnderTimeDefault records two
// calls with distinct created_at timestamps (more than 1s apart, outside
// ReadInOneSecond) and replays both with the exact same live created_at value:
//   - under the T2 time default (TimeForm=true), both match and bind cleanly;
//   - under strict times (TimeForm=false), the second call is refused by TwoValues;
//   - a non-clock variable, word-level bind, format mismatch (epoch-s vs ms),
//     or undeclared key place (_id) is still refused even under TimeForm=true;
//   - a key place (_id) explicitly declared by a keploy.yml clock rule is
//     allowed under TimeForm=true and refused under strict times.
func TestVariables_TwoDistinctCreatedAtValuesCoincideUnderTimeDefault(t *testing.T) {
	const (
		recT1   = "1764886801"
		recT2   = "1764886810"
		liveT   = "1764900000"
		liveMsT = "1764900000000"
	)
	clk1 := []models.ClockRead{{At: time.Unix(1764886801, 0).UTC(), Res: time.Second}}
	clk2 := []models.ClockRead{{At: time.Unix(1764886810, 0).UTC(), Res: time.Second}}
	idClockRule := []models.DeclaredSource{{
		Rule:  "id-ts",
		Kind:  models.DeclaredSourceClock,
		Field: "body._id",
		Clock: &models.ClockOffset{Res: time.Second},
	}}
	idArrayClockRule := []models.DeclaredSource{{
		Rule:  "items-id-ts",
		Kind:  models.DeclaredSourceClock,
		Field: "body.items[0]._id",
		Clock: &models.ClockOffset{Res: time.Second},
	}}
	idWordClockRule := []models.DeclaredSource{{
		Rule:  "id-word-ts",
		Kind:  models.DeclaredSourceClock,
		Field: "body._id",
		Clock: &models.ClockOffset{
			Res:  time.Second,
			Word: models.ClockWordOf("prefix "+recT2, 7, len("prefix "+recT2)),
		},
	}}
	idClaimClockRule := []models.DeclaredSource{{
		Rule:  "id-claim-ts",
		Kind:  models.DeclaredSourceClock,
		Field: "body._id",
		Clock: &models.ClockOffset{Res: time.Second, Claim: "exp"},
	}}

	for _, tc := range []struct {
		name     string
		timeForm bool
		firstB   string
		live1    string
		firstV   models.MockVariables
		secondRB string
		secondB  string
		secondV  models.MockVariables
		sources  map[string][]models.DeclaredSource
		wantOK   bool
		wantMiss string
	}{
		{
			name:     "two distinct created_at clock binds coincide under T2 default",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","created_at":` + recT2 + `}`,
			secondB:  `{"name":"c2","created_at":` + liveT + `}`,
			secondV:  models.MockVariables{"created_at-2": {Recorded: recT2, Bind: "body.created_at", Clock: clk2}},
			wantOK:   true,
		},
		{
			name:     "two distinct created_at clock binds refused under strict times",
			timeForm: false,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","created_at":` + recT2 + `}`,
			secondB:  `{"name":"c2","created_at":` + liveT + `}`,
			secondV:  models.MockVariables{"created_at-2": {Recorded: recT2, Bind: "body.created_at", Clock: clk2}},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
		{
			name:     "unmarked non-clock variable still refused when coinciding with created_at under T2",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","created_at":` + recT2 + `}`,
			secondB:  `{"name":"c2","created_at":` + liveT + `}`,
			secondV:  models.MockVariables{"cluster_num": {Recorded: recT2, Bind: "body.created_at"}},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
		{
			name:     "key place _id still refused even with clock under T2",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","_id":` + recT2 + `}`,
			secondB:  `{"name":"c2","_id":` + liveT + `}`,
			secondV:  models.MockVariables{"id_ts": {Recorded: recT2, Bind: "body._id", Clock: clk2}},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
		{
			name:     "key place _id explicitly declared by clock rule coincides under T2",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","_id":` + recT2 + `}`,
			secondB:  `{"name":"c2","_id":` + liveT + `}`,
			secondV:  models.MockVariables{"id_ts": {Recorded: recT2, Bind: "body._id", Clock: clk2}},
			sources:  map[string][]models.DeclaredSource{"mock-2": idClockRule},
			wantOK:   true,
		},
		{
			name:     "key place _id explicitly declared by clock rule refused under strict times",
			timeForm: false,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","_id":` + recT2 + `}`,
			secondB:  `{"name":"c2","_id":` + liveT + `}`,
			secondV:  models.MockVariables{"id_ts": {Recorded: recT2, Bind: "body._id", Clock: clk2}},
			sources:  map[string][]models.DeclaredSource{"mock-2": idClockRule},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
		{
			name:     "key place _id in array element declared by clock rule coincides via LeafPath fallback under T2",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","items":[{"_id":` + recT2 + `}]}`,
			secondB:  `{"name":"c2","items":[{"_id":` + liveT + `}]}`,
			secondV:  models.MockVariables{"id_ts": {Recorded: recT2, Bind: `body.items[0]["_id"]`, Clock: clk2}},
			sources:  map[string][]models.DeclaredSource{"mock-2": idArrayClockRule},
			wantOK:   true,
		},
		{
			name:     "key place _id in array element declared by clock rule refused under strict times",
			timeForm: false,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","items":[{"_id":` + recT2 + `}]}`,
			secondB:  `{"name":"c2","items":[{"_id":` + liveT + `}]}`,
			secondV:  models.MockVariables{"id_ts": {Recorded: recT2, Bind: `body.items[0]["_id"]`, Clock: clk2}},
			sources:  map[string][]models.DeclaredSource{"mock-2": idArrayClockRule},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
		{
			name:     "key place _id with word-level declared clock rule stays refused under T2",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","_id":` + recT2 + `}`,
			secondB:  `{"name":"c2","_id":` + liveT + `}`,
			secondV:  models.MockVariables{"id_ts": {Recorded: recT2, Bind: "body._id", Clock: clk2}},
			sources:  map[string][]models.DeclaredSource{"mock-2": idWordClockRule},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
		{
			name:     "key place _id with JWT-claim declared clock rule stays refused under T2",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","_id":` + recT2 + `}`,
			secondB:  `{"name":"c2","_id":` + liveT + `}`,
			secondV:  models.MockVariables{"id_ts": {Recorded: recT2, Bind: "body._id", Clock: clk2}},
			sources:  map[string][]models.DeclaredSource{"mock-2": idClaimClockRule},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
		{
			name:     "format mismatch (epoch seconds recorded, epoch ms live) refused under T2",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":` + recT1 + `}`,
			live1:    `{"name":"c1","created_at":` + liveMsT + `}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","created_at":` + recT2 + `}`,
			secondB:  `{"name":"c2","created_at":` + liveMsT + `}`,
			secondV:  models.MockVariables{"created_at-2": {Recorded: recT2, Bind: "body.created_at", Clock: clk2}},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
		{
			name:     "word-level bind (#0) inside string refused even with clock under T2",
			timeForm: true,
			firstB:   `{"name":"c1","created_at":"` + recT1 + `"}`,
			live1:    `{"name":"c1","created_at":"` + liveT + `"}`,
			firstV:   models.MockVariables{"created_at": {Recorded: recT1, Bind: "body.created_at", Clock: clk1}},
			secondRB: `{"name":"c2","note":"` + recT2 + ` tag"}`,
			secondB:  `{"name":"c2","note":"` + liveT + ` tag"}`,
			secondV:  models.MockVariables{"word_ts": {Recorded: recT2, Bind: "body.note#0", Clock: clk2}},
			wantOK:   false,
			wantMiss: "they were two values when the test was recorded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			m1 := at(varMock("mock-1", "POST", "http://store/clusters", tc.firstB, 201, `{}`, tc.firstV), 1)
			m2 := at(varMock("mock-2", "POST", "http://store/clusters", tc.secondRB, 201, `{}`, tc.secondV), 2)

			h := newHTTP()
			db := timedSourcesVarDb{varDb: &varDb{perTest: []*models.Mock{m1, m2}}, timeForm: tc.timeForm, sources: tc.sources}
			match := func(body string) (bool, *models.Mock, *matchDiag) {
				ok, stub, diag, err := h.match(t.Context(), liveReq("POST", "/clusters", body), db, nil, nil, nil, true, false, false, true, true)
				if err != nil {
					t.Fatalf("match: %v", err)
				}
				return ok, stub, diag
			}
			if ok, stub, diag := match(tc.live1); !ok || stub.Name != "mock-1" {
				t.Fatalf("first cluster create should match mock-1: ok=%v stub=%v diag=%+v", ok, stub, diag)
			}
			ok, stub, diag := match(tc.secondB)
			if tc.wantOK {
				if !ok || stub.Name != "mock-2" {
					t.Fatalf("second cluster create should match mock-2: ok=%v stub=%v diag=%+v", ok, stub, diag)
				}
				return
			}
			wantProblem(t, ok, diag, tc.wantMiss)
		})
	}
}
