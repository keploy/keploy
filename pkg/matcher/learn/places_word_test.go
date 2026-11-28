package learn

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// wordRecording is an HTTP recording whose request holds a word variable's
// fields: a path segment, a query value, a header, a cookie and a body text,
// beside a JSON key and a query name that end in #<digits>, as a name
// written before word addresses may.
func wordRecording(vars models.MockVariables) *models.Mock {
	return &models.Mock{Name: "mock-1", Kind: models.HTTP, Spec: models.MockSpec{
		HTTPReq: &models.HTTPReq{
			Method: "PUT",
			URL:    "http://store/apps/app-appRec7?ref=by+appRec7&page%231=appRec7",
			Header: map[string]string{"X-App": "appRec7 v2", "Cookie": "uid=appRec7; theme=dark"},
			Body:   `{"data":{"note":"made by appRec7 at boot"},"a#0":"appRec7","a":"one two"}`,
		},
		Variables: vars,
	}}
}

// A mock's variable place names the leaf the replay reads it at
// (VariableLeafPath): a word address, or a decode step, names its field's
// leaf, never a leaf named "<field>#<n>"; a place the recording holds as
// written (a legacy name ending in #<digits>) names its own leaf; and a
// recording keploy reads no request of reads every place as a word address.
func TestAVariablePlaceNamesTheLeafItsReplayReads(t *testing.T) {
	m := wordRecording(nil)
	for place, want := range map[string]string{
		"url.path[1]#1":            "url.path.1",
		"url.query.ref#1":          "url.query.ref",
		"header.X-App#0":           "header.x-app",
		"header.Cookie|cookie.uid": "header.cookie",
		"body.data.note#2":         "body.data.note",
		"body.data.note":           "body.data.note",
		"body.a#0":                 "body.a#0",
		"url.query.page#1":         "url.query.page#1",
		"body.a#1":                 "body.a",
	} {
		if got, ok := VariableLeafPath(m, place); !ok || got != want {
			t.Errorf("VariableLeafPath(%q) = %q, %v; want %q", place, got, ok, want)
		}
	}
	other := &models.Mock{Name: "mock-2", Kind: models.Mongo}
	if got, ok := VariableLeafPath(other, "body.a#0"); !ok || got != "body.a" {
		t.Errorf("with no request to read: %q, %v; want body.a", got, ok)
	}
	if _, ok := VariableLeafPath(m, "nowhere"); ok {
		t.Error("a string of no place named a leaf")
	}
}

// Learned noise at the field a word variable stands in is dropped, as at a
// whole variable's place: a variable's place is never noise. A place the
// recording holds as written keeps the noise of the field its name begins
// with.
func TestMergeLearnedDropsNoiseAtAWordVariablesField(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	noise := func() models.MockState {
		return models.MockState{ReqBodyNoise: map[string][]string{"body.data.note": nil, "body.a": nil, "body.a#0": nil, "url.path.1": nil}}
	}
	for _, c := range []struct {
		name    string
		m       *models.Mock
		dropped []string
		kept    []string
	}{
		{name: "body word", m: wordRecording(nil), dropped: []string{"body.data.note"}},
		{name: "segment word", m: wordRecording(models.MockVariables{"seg": {Recorded: "appRec7", Use: []string{"url.path[1]#1"}}}), dropped: []string{"url.path.1"}},
		{name: "legacy name", m: wordRecording(models.MockVariables{"legacy": {Recorded: "appRec7", Bind: "body.a#0"}}), dropped: []string{"body.a#0"}, kept: []string{"body.a"}},
		{name: "no request", m: &models.Mock{Name: "mock-1"}, dropped: []string{"body.data.note"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			binds := models.MockVariables{"appId": {Recorded: "appRec7", Bind: "body.data.note#2"}}
			if c.m.Spec.Variables != nil {
				binds = nil
			}
			MergeLearned(c.m, noise(), binds)
			for _, k := range c.dropped {
				if _, ok := c.m.Spec.ReqBodyNoise[k]; ok {
					t.Errorf("noise at %s, a variable's field, was kept: %v", k, c.m.Spec.ReqBodyNoise)
				}
			}
			for _, k := range c.kept {
				if _, ok := c.m.Spec.ReqBodyNoise[k]; !ok {
					t.Errorf("noise at %s, no variable's field, was dropped: %v", k, c.m.Spec.ReqBodyNoise)
				}
			}
		})
	}
}

// A cookie read by name is placed by its own value, which the replay holds
// to the recording whatever the header's noise: learned noise at its header
// (a session cookie beside it that changes each run) survives the merge.
// A word of the header itself is placed by the whole header, so noise there
// is dropped, as at a whole variable's header.
func TestMergeLearnedKeepsHeaderNoiseBesideACookieReadByName(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	for place, kept := range map[string]bool{
		"header.Cookie|cookie.uid":   true,
		"header.Cookie|cookie.uid#0": true,
		"header.cookie|cookie.uid":   true,
		"header.Cookie#1":            false,
		"header.Cookie|pct#1":        false,
		"header.Cookie":              false,
	} {
		m := wordRecording(nil)
		MergeLearned(m, models.MockState{ReqBodyNoise: map[string][]string{"header.cookie": nil}},
			models.MockVariables{"uid": {Recorded: "appRec7", Bind: place}})
		if _, ok := m.Spec.ReqBodyNoise["header.cookie"]; ok != kept {
			t.Errorf("a bind at %s: header noise kept %v, want %v (%v)", place, ok, kept, m.Spec.ReqBodyNoise)
		}
	}
}

// TestVarNameParsesWordAddressedPlaces verifies that varName falls back to
// variables.ParseAddress when variables.Parse rejects indexed path word/step
// addresses (such as url.path[3]#0 -> "path3", never "var") while preserving
// existing query, header, and body word-suffixed variable names.
func TestVarNameParsesWordAddressedPlaces(t *testing.T) {
	for place, want := range map[string]string{
		"url.path[3]#0":            "path3",
		"url.path[3]":              "path3",
		"url.path[3]|b64#1":        "path3",
		"url.query.appId#0":        "appId0",
		"url.query.appId":          "appId",
		"header.X-Req#1":           "X-Req1",
		"body.cmd.query.token#1":   "token1",
		"body.x[0]#1":              "x",
		"body.items[0].ref.$oid#0": "ref",
		"body.run-x#0":             "var-run-x0",
		"body.$date#0":             "var",
		"nowhere":                  "var",
	} {
		if got := varName(place); got != want {
			t.Errorf("varName(%q) = %q; want %q", place, got, want)
		}
	}
}

// TestDecideWordAddressedPathAndQueryBindProduceCleanVarName wires a full
// Decide + Tracker.Name flow for word-addressed binds on url.path[3]#0 and
// url.query.appId#0, proving url.path[3]#0 gets "path3" (never "var") while
// url.query.appId#0 keeps its existing "appId0" naming.
func TestDecideWordAddressedPathAndQueryBindProduceCleanVarName(t *testing.T) {
	base := time.Date(2026, 11, 24, 6, 45, 0, 0, time.UTC)
	gap := 65 * time.Second
	const (
		recWord  = "7a8b9c0d1e2f3a4b"
		liveWord = "1f2e3d4c5b6a7980"
	)

	cases := []struct {
		name       string
		leafPath   string
		place      string
		recVal     string
		liveVal    string
		wantFromAt string
		wantName   string
	}{
		{
			name:       "path_segment_word",
			leafPath:   "url.path.3",
			place:      "url.path[3]",
			recVal:     recWord + "-suffix",
			liveVal:    liveWord + "-suffix",
			wantFromAt: "url.path[3]#0",
			wantName:   "path3",
		},
		{
			name:       "query_param_word",
			leafPath:   "url.query.appId",
			place:      "url.query.appId",
			recVal:     recWord + "-suffix",
			liveVal:    liveWord + "-suffix",
			wantFromAt: "url.query.appId#0",
			wantName:   "appId0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mAt := base.Add(10 * time.Millisecond)
			src := Earlier{
				Mock:    "mock-1",
				At:      mAt,
				Own:     true,
				Payload: oPayload("mock-1", mAt),
				Seen: []Seen{{
					Side:  Request,
					Leaf:  Leaf{Path: tc.leafPath, Type: String, Value: tc.recVal},
					Live:  tc.liveVal,
					Place: tc.place,
				}},
			}
			in := iCall("body.ref", String, recWord, liveWord, base.Add(20*time.Millisecond), base.Add(gap+20*time.Millisecond), nil, []Earlier{src}, nil)
			in.Drifts = clockedDrifts()
			ds := Decide(in)
			if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "mock-1" || ds[0].FromAt.String() != tc.wantFromAt {
				t.Fatalf("Decide = %s (fromAt=%q); want OutcomeValue from mock-1 at %q", oDescribe(ds), func() string {
					if len(ds) > 0 {
						return ds[0].FromAt.String()
					}
					return ""
				}(), tc.wantFromAt)
			}
			tr := NewTracker()
			tr.Begin()
			n, _, _, _ := tr.Test()
			gotName, ok := tr.Name(n, ds[0].From.Mock, ds[0].FromAt.String(), nil)
			if !ok || gotName != tc.wantName {
				t.Fatalf("Tracker.Name(%q, %q) = %q, %v; want %q, true", ds[0].From.Mock, ds[0].FromAt.String(), gotName, ok, tc.wantName)
			}
		})
	}
}
