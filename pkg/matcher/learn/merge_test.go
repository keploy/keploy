package learn

import (
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// What a set's first cycle learned is put on a copy of each recording it was
// learned for, as the recording carries it once persisted: noise, the
// mock's own variables, and the variables other mocks bind at it. A
// recording nothing was learned for is handed out as it is.
func TestKeptLearningPutsWhatWasLearnedOnACopyOfTheRecording(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	kept := NewKeptLearning([]models.MockState{
		{Name: "mock-1", ReqBodyNoise: map[string][]string{"body.at": nil}},
		{Name: "mock-2", Binds: map[string]models.MockVariables{"mock-3": {"id": {Recorded: "42", Bind: "body.id"}}}},
		{Name: "mock-4"},
	})
	if kept == nil {
		t.Fatal("learning that carries noise and binds was read as none")
	}
	one := &models.Mock{Name: "mock-1"}
	got := kept.Onto(one)
	if got == one {
		t.Fatal("the learned noise was put on the recording itself, not a copy")
	}
	if one.Spec.ReqBodyNoise != nil {
		t.Fatalf("the recording itself was changed: %v", one.Spec.ReqBodyNoise)
	}
	if _, ok := got.Spec.ReqBodyNoise["body.at"]; !ok {
		t.Fatalf("the learned noise is not on the copy: %v", got.Spec.ReqBodyNoise)
	}
	three := &models.Mock{Name: "mock-3"}
	kept.Into(three)
	if v, ok := three.Spec.Variables["id"]; !ok || v.Bind != "body.id" || v.Recorded != "42" {
		t.Fatalf("the variable another mock binds at mock-3 is not on it: %+v", three.Spec.Variables)
	}
	for _, name := range []string{"mock-2", "mock-4", "mock-9"} {
		m := &models.Mock{Name: name}
		if kept.Onto(m) != m || kept.Has(name) {
			t.Fatalf("%s, which nothing was learned on, was not handed out as it is", name)
		}
	}
	if NewKeptLearning([]models.MockState{{Name: "mock-4"}}) != nil {
		t.Fatal("states that carry no learning were read as learning")
	}
	var none *KeptLearning
	m := &models.Mock{Name: "mock-1"}
	if none.Onto(m) != m {
		t.Fatal("no learning changed a recording")
	}
	none.Into(m)
	if !reflect.DeepEqual(m, &models.Mock{Name: "mock-1"}) {
		t.Fatal("no learning changed a recording")
	}
}

// A set's learning that holds only clock reads is learning (FoldLearned
// keeps its state, KeptLearning puts it on the recording), and noise at a
// clock read's place, learned or on the recording, is dropped: the place
// stays compared. Two states' clock reads for one place merge onto a
// recording as their Meet in either order.
func TestKeptLearningPutsAClockReadOnTheRecordingAndNoNoiseThere(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	ms := time.Millisecond
	ttl := models.ClockOffset{Min: 30*time.Minute - 20*ms, Max: 30*time.Minute + 10*ms, Res: ms}
	later := models.ClockOffset{Min: 30*time.Minute - 5*ms, Max: 30*time.Minute + 40*ms, Res: ms}
	kept := NewKeptLearning([]models.MockState{{Name: "mock-1", Clocks: map[string]models.ClockOffset{"body.exp": ttl}, ReqBodyNoise: map[string][]string{"body.exp": nil}}})
	if !kept.Has("mock-1") {
		t.Fatal("a state with a clock read holds no learning")
	}
	if !NewKeptLearning([]models.MockState{{Name: "mock-2", Clocks: map[string]models.ClockOffset{"body.at": ttl}}}).Has("mock-2") {
		t.Fatal("a state with only a clock read, no noise or variable, holds no learning")
	}
	// Noise at a clock read's place, learned with it or with one on the
	// recording, is not listed as added: the place stays compared.
	onDisk := &models.Mock{Name: "m", Spec: models.MockSpec{Clocks: map[string]models.ClockOffset{"body.exp": ttl}}}
	added := MergeLearned(onDisk, models.MockState{ReqBodyNoise: map[string][]string{"body.exp": nil, "body.at": nil}, Clocks: map[string]models.ClockOffset{"body.at": ttl}}, nil)
	if want := []string{"body.at (" + ttl.String() + ")"}; !reflect.DeepEqual(added, want) || len(onDisk.Spec.ReqBodyNoise) != 0 {
		t.Fatalf("added %v, noise %v; want %v and no noise at either clock read's place", added, onDisk.Spec.ReqBodyNoise, want)
	}
	rec := &models.Mock{Name: "mock-1", Spec: models.MockSpec{ReqBodyNoise: map[string][]string{"body.exp": nil, "body.trace": nil}}}
	got := kept.Onto(rec)
	if !reflect.DeepEqual(got.Spec.Clocks, map[string]models.ClockOffset{"body.exp": ttl}) || len(got.Spec.ReqBodyNoise) != 1 || !hasKey(got.Spec.ReqBodyNoise, "body.trace") {
		t.Fatalf("onto the recording: clocks %+v, noise %v; want body.exp a clock read and no noise there", got.Spec.Clocks, got.Spec.ReqBodyNoise)
	}
	if len(rec.Spec.Clocks) != 0 || len(rec.Spec.ReqBodyNoise) != 2 {
		t.Fatal("Onto changed the recording")
	}
	for _, order := range [][]models.ClockOffset{{ttl, later}, {later, ttl}} {
		m := &models.Mock{Name: "m"}
		var added []string
		for _, o := range order {
			added = append(added, MergeLearned(m, models.MockState{Clocks: map[string]models.ClockOffset{"body.exp": o}}, nil)...)
		}
		want := ttl.Meet(later)
		if m.Spec.Clocks["body.exp"] != want || len(added) != 2 || added[1] != "body.exp ("+want.String()+")" {
			t.Fatalf("%v: clock %+v, added %v; want %+v", order, m.Spec.Clocks, added, want)
		}
		if again := MergeLearned(m, models.MockState{Clocks: map[string]models.ClockOffset{"body.exp": order[0]}}, nil); len(again) != 0 {
			t.Fatalf("a clock read already held is added again: %v", again)
		}
	}
	t.Setenv("KEPLOY_PROVEN", "")
	m := &models.Mock{Name: "m", Spec: models.MockSpec{Clocks: map[string]models.ClockOffset{"body.exp": ttl}}}
	if added := MergeLearned(m, models.MockState{ReqBodyNoise: map[string][]string{"body.exp": nil}, Clocks: map[string]models.ClockOffset{"body.at": ttl}}, nil); !reflect.DeepEqual(added, []string{"body.exp (noise)"}) || !reflect.DeepEqual(m.Spec.Clocks, map[string]models.ClockOffset{"body.exp": ttl}) {
		t.Fatalf("switch off: added %v, clocks %+v; want noise merged as always and the clock reads as they were", added, m.Spec.Clocks)
	}
}

func hasKey(m map[string][]string, k string) bool { _, ok := m[k]; return ok }

// A value test B both binds for itself (create, then read it back) and a
// later test C reuses is one variable: the run's, which C binds at B's
// create, takes the place, and B's own read reads it too. A recording place
// so never carries two names (a replay refuses one that does). Test D's own
// variable of the same name is D's and stays so; nothing is changed without
// a run's bind, and the states handed in are left as they were.
func TestTheRunsVariableTakesTheEarlierTestsOwnPlace(t *testing.T) {
	v := func(bind string, use ...string) models.MockVariable {
		return models.MockVariable{Recorded: "o-1", Bind: bind, Use: use}
	}
	states := map[string]models.MockState{
		"mock-0": {Name: "mock-0"},
		"mock-1": {Name: "mock-1", Variables: models.MockVariables{"order": v("", "path1")},
			Binds: map[string]models.MockVariables{"mock-0": {"order": v("body.order")}}},
		"mock-2": {Name: "mock-2", Variables: models.MockVariables{"run-order": v("", "path1")},
			Binds: map[string]models.MockVariables{"mock-0": {"run-order": v("body.order")}}},
		"mock-5": {Name: "mock-5", Variables: models.MockVariables{"order": {Recorded: "o-3", Bind: "body.order", Echo: true, Answer: []string{"body.id"}}}},
		"mock-6": {Name: "mock-6", Variables: models.MockVariables{"order": {Recorded: "o-3", Use: []string{"path1"}}},
			Binds: map[string]models.MockVariables{"mock-5": {"order": {Recorded: "o-3", Bind: "body.order"}}}},
	}
	owner := map[string]string{"mock-0": "TestB", "mock-1": "TestB", "mock-2": "TestC", "mock-5": "TestD", "mock-6": "TestD"}
	testOf := func(m string) string { return owner[m] }
	before := map[string]models.MockState{}
	for k, st := range states {
		before[k] = st
	}
	out, taken := RunTakesPlaces(states, testOf)
	if want := []Taken{{Test: "TestB", Own: "order", Run: "run-order", Mock: "mock-0", Place: "body.order"}}; !reflect.DeepEqual(taken, want) {
		t.Fatalf("taken %+v; want %+v", taken, want)
	}
	if got := out["mock-1"]; !reflect.DeepEqual(got.Variables, models.MockVariables{"run-order": v("", "path1")}) ||
		!reflect.DeepEqual(got.Binds, map[string]models.MockVariables{"mock-0": {"run-order": v("body.order")}}) {
		t.Fatalf("test B's read: %+v; want it to read the run's variable, bound at its create", got)
	}
	for _, m := range []string{"mock-0", "mock-2", "mock-5", "mock-6"} {
		if !reflect.DeepEqual(out[m], states[m]) {
			t.Fatalf("%s became %+v; want it as it was (%+v)", m, out[m], states[m])
		}
	}
	if !reflect.DeepEqual(states, before) || states["mock-1"].Variables["order"].Use[0] != "path1" {
		t.Fatalf("the states handed in changed: %+v", states)
	}
	if _, binds := FoldLearned(out); len(binds["mock-0"]) != 1 {
		t.Fatalf("test B's create binds %+v; want one variable at its place", binds["mock-0"])
	}

	// A run's variable bound where test B's own one is used (its read's
	// path) takes it too; the lesser run's name takes it where two are
	// bound at its places, whatever the order the states are read in.
	states["mock-3"] = models.MockState{Name: "mock-3", Variables: models.MockVariables{"run-a": v("", "path1")},
		Binds: map[string]models.MockVariables{"mock-1": {"run-a": v("path1")}}}
	owner["mock-3"] = "TestE"
	for i := 0; i < 20; i++ {
		_, taken = RunTakesPlaces(states, testOf)
		if want := []Taken{{Test: "TestB", Own: "order", Run: "run-a", Mock: "mock-1", Place: "path1"}}; !reflect.DeepEqual(taken, want) {
			t.Fatalf("taken %+v; want %+v", taken, want)
		}
	}

	// With no run's bind, or no test's own name at its place, nothing.
	alone := map[string]models.MockState{"mock-5": states["mock-5"], "mock-6": states["mock-6"]}
	if out, taken := RunTakesPlaces(alone, testOf); taken != nil || !reflect.DeepEqual(out, alone) {
		t.Fatalf("no run's variable: %+v %+v; want nothing taken", out, taken)
	}
	delete(owner, "mock-1")
	delete(owner, "mock-0")
	if _, taken := RunTakesPlaces(states, testOf); taken != nil {
		t.Fatalf("a state of no test: taken %+v; want none (the start-up's carry no test's variable)", taken)
	}
}

// A clock read at a variable's place stays, and so does the variable,
// whichever arrived first, on disk or in the state: the replay checks both.
// The value can be the application's clock and flow on to a later call: an
// insert's createdAt the app reads back and compares with what it wrote.
// With the variable alone, a createdAt an hour off the app's clock passes
// (nothing checks it against the clock); with the clock read alone, the
// read-back answer holds the recorded value, not the one the app wrote.
// Two clock reads of one second are no variable at all (classifyRead), so
// such a place binds nothing and keeps its read alone.
func TestAClockReadAtAVariablesPlaceStays(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	read := models.ClockOffset{Res: time.Millisecond, Layout: "epoch-ms"}
	ev := []models.ClockRead{{At: time.UnixMilli(1793336932123), Res: time.Millisecond}}
	// Fresh maps per row: MergeLearned edits the mock it merges into, so a
	// row that puts these on disk must not change what a later row sees.
	bind := func() models.MockVariables {
		return models.MockVariables{"createdAt": {Recorded: "1793336932123", Bind: "body.doc.createdAt", Clock: ev}}
	}
	both := func() map[string]models.ClockOffset {
		return map[string]models.ClockOffset{"body.doc.createdAt": read, "body.doc.updatedAt": read}
	}
	for name, row := range map[string]struct {
		disk  models.MockSpec
		st    models.MockState
		binds models.MockVariables
		added bool // the merge reports the clock read at the variable's place as added
	}{
		"both in one record":        {st: models.MockState{Clocks: both()}, binds: bind(), added: true},
		"the clock read on disk":    {disk: models.MockSpec{Clocks: both()}, binds: bind()},
		"the variable on disk":      {disk: models.MockSpec{Variables: bind()}, st: models.MockState{Clocks: both()}, added: true},
		"a use, the clock in state": {st: models.MockState{Clocks: both(), Variables: models.MockVariables{"createdAt": {Recorded: "1793336932123", Use: []string{"body.doc.createdAt"}}}}, added: true},
	} {
		m := &models.Mock{Name: "mock-12", Spec: row.disk}
		said := false
		for _, a := range MergeLearned(m, row.st, row.binds) {
			said = said || a == "body.doc.createdAt ("+read.String()+")"
		}
		if said != row.added {
			t.Errorf("%s: the merge reports the clock read at the variable's place as added: %v; want %v", name, said, row.added)
		}
		for _, place := range []string{"body.doc.createdAt", "body.doc.updatedAt"} {
			if got, clock := m.Spec.Clocks[place]; !clock || got != read {
				t.Errorf("%s: the clock read at %s is %+v (%v); want %+v kept, the replay checks it", name, place, got, clock, read)
			}
		}
		if len(m.Spec.Variables) != 1 {
			t.Errorf("%s: variables %+v; want the one variable kept", name, m.Spec.Variables)
		}
		if v, ok := m.Spec.Variables["createdAt"]; ok && v.Bind != "" && !reflect.DeepEqual(v.Clock, ev) {
			t.Errorf("%s: the bind's clock evidence is %+v; want %+v", name, v.Clock, ev)
		}
	}
}

// A mock keploy mock derive or generate wrote (its authored block set) takes
// none of what a run learned, with the proven switch on or off: no noise, no
// variable, no bind another mock's use names and no clock read is written
// onto it, so it is matched only as its author declared. The same learning
// still goes onto a recorded mock.
func TestLearningIsNeverWrittenOntoAnAuthoredMock(t *testing.T) {
	st := models.MockState{
		Name:         "mock-1",
		ReqBodyNoise: map[string][]string{"body.at": nil},
		Variables:    models.MockVariables{"id": {Recorded: "42", Use: []string{"body.id"}}},
		Clocks:       map[string]models.ClockOffset{"body.ts": {}},
	}
	binds := models.MockVariables{"order": {Recorded: "7", Bind: "body.order"}}
	authored := func() *models.Mock {
		return &models.Mock{Name: "mock-1", Spec: models.MockSpec{
			Authored:     &models.Authored{How: models.AuthoredGenerated, Reason: "declined card"},
			ReqBodyNoise: map[string][]string{"body.key": nil},
		}}
	}
	for _, proven := range []string{"1", ""} {
		t.Setenv("KEPLOY_PROVEN", proven)
		mk := authored()
		if added := MergeLearned(mk, st, binds); len(added) != 0 {
			t.Fatalf("KEPLOY_PROVEN=%q: learning was written onto an authored mock: %v", proven, added)
		}
		if !reflect.DeepEqual(mk, authored()) {
			t.Fatalf("KEPLOY_PROVEN=%q: the authored mock changed: %+v", proven, mk.Spec)
		}
		kept := NewKeptLearning([]models.MockState{st})
		if kept == nil {
			t.Fatalf("KEPLOY_PROVEN=%q: the learning was read as none", proven)
		}
		got := kept.Onto(authored())
		if len(got.Spec.ReqBodyNoise) != 1 || len(got.Spec.Variables) != 0 || len(got.Spec.Clocks) != 0 {
			t.Fatalf("KEPLOY_PROVEN=%q: a retry cycle is served the authored mock with learning on it: noise %v, variables %v, clocks %v",
				proven, got.Spec.ReqBodyNoise, got.Spec.Variables, got.Spec.Clocks)
		}
		rec := &models.Mock{Name: "mock-1"}
		if added := MergeLearned(rec, st, binds); len(added) == 0 {
			t.Fatalf("KEPLOY_PROVEN=%q: the same learning was not written onto a recorded mock", proven)
		}
	}
}

func TestMergeLearnedSkipsIncomingDeclaredAndPreservesMockDeclared(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")

	learnedExisting := models.MockVariable{Recorded: "o-1", Bind: "body.id"}
	declaredExisting := models.MockVariable{
		Recorded: "Bearer rec-1",
		Use:      []string{"header.Authorization"},
		Source:   models.VariableSourceDeclared,
	}
	learnedState := models.MockVariable{Recorded: "o-2", Use: []string{"url.path[2]"}}
	declaredState := models.MockVariable{
		Recorded: "Bearer rec-2",
		Use:      []string{"header.X-Declared"},
		Source:   models.VariableSourceDeclared,
	}
	learnedBind := models.MockVariable{Recorded: "o-3", Bind: "body.orderId"}
	declaredBind := models.MockVariable{
		Recorded: "Bearer rec-3",
		Bind:     "header.X-Declared-Bind",
		Source:   models.VariableSourceDeclared,
	}
	// Collision: declared entry in st.Variables shares name "o3" with learnedBind.
	declaredCollision := models.MockVariable{
		Recorded: "o-3",
		Use:      []string{"header.Authorization"},
		Source:   models.VariableSourceDeclared,
	}

	mock := &models.Mock{
		Name: "mock-1",
		Spec: models.MockSpec{
			Variables: models.MockVariables{
				"existing": learnedExisting,
				"declOnM":  declaredExisting,
			},
		},
	}
	st := models.MockState{
		Name: "mock-1",
		Variables: models.MockVariables{
			"fromState": learnedState,
			"declSt":    declaredState,
			"o3":        declaredCollision,
		},
	}
	binds := models.MockVariables{
		"o3":       learnedBind,
		"declBind": declaredBind,
	}

	_ = MergeLearned(mock, st, binds)

	// In-memory declared variable on mock (declOnM) is preserved so served
	// overlays (KeptLearning.Onto) keep it; incoming declared entries in st and
	// binds are ignored so they never merge into learned variables.
	want := models.MockVariables{
		"existing":  learnedExisting,
		"declOnM":   declaredExisting,
		"fromState": learnedState,
		"o3":        learnedBind,
	}
	if !reflect.DeepEqual(mock.Spec.Variables, want) {
		t.Fatalf("MergeLearned variables =\n%#v\nwant:\n%#v", mock.Spec.Variables, want)
	}
	// Persisted() still strips declOnM before disk write-back.
	wantPersisted := models.MockVariables{
		"existing":  learnedExisting,
		"fromState": learnedState,
		"o3":        learnedBind,
	}
	if got := mock.Spec.Variables.Persisted(); !reflect.DeepEqual(got, wantPersisted) {
		t.Fatalf("Persisted() after MergeLearned =\n%#v\nwant:\n%#v", got, wantPersisted)
	}
}

func TestFoldLearnedSkipsDeclaredBinds(t *testing.T) {
	learnedBind := models.MockVariable{Recorded: "o-1", Bind: "body.orderId"}
	declaredBind := models.MockVariable{
		Recorded: "Bearer rec-1",
		Use:      []string{"header.Authorization"},
		Source:   models.VariableSourceDeclared,
	}
	states := map[string]models.MockState{
		"mock-2": {
			Name: "mock-2",
			Binds: map[string]models.MockVariables{
				"mock-1": {
					"orderId":  learnedBind,
					"declBind": declaredBind,
				},
				"mock-only-decl": {
					"declOnly": declaredBind,
				},
			},
		},
	}

	withLearning, binds := FoldLearned(states)
	if _, ok := binds["mock-only-decl"]; ok {
		t.Fatalf("FoldLearned created binds entry for declared-only target: %#v", binds)
	}
	if _, ok := withLearning["mock-only-decl"]; ok {
		t.Fatalf("FoldLearned created bare state for declared-only target: %#v", withLearning)
	}
	wantBinds := models.MockVariables{"orderId": learnedBind}
	if !reflect.DeepEqual(binds["mock-1"], wantBinds) {
		t.Fatalf("FoldLearned binds[mock-1] = %#v, want %#v (no empty {} for declared bind)", binds["mock-1"], wantBinds)
	}
}

func TestMergeVariableNeverPromotesDeclared(t *testing.T) {
	learned := models.MockVariable{
		Recorded: "v-1",
		Bind:     "body.id",
		Use:      []string{"url.path[1]"},
	}
	declared := models.MockVariable{
		Recorded: "v-1",
		Use:      []string{"header.Authorization"},
		Answer:   []string{"body.auth"},
		Source:   models.VariableSourceDeclared,
	}

	if got := MergeVariable(learned, declared); !reflect.DeepEqual(got, learned) {
		t.Fatalf("MergeVariable(learned, declared) = %+v, want %+v", got, learned)
	}
	if got := MergeVariable(declared, learned); !reflect.DeepEqual(got, learned) {
		t.Fatalf("MergeVariable(declared, learned) = %+v, want %+v", got, learned)
	}
	bothDecl := MergeVariable(declared, models.MockVariable{
		Recorded: "v-1",
		Use:      []string{"header.X-Other"},
		Source:   models.VariableSourceDeclared,
	})
	if bothDecl.Source != models.VariableSourceDeclared {
		t.Fatalf("MergeVariable(declared, declared) lost Source: %+v", bothDecl)
	}
}

func TestMergeVariable_PreservesFormatMintedAndStripsBindFromUse(t *testing.T) {
	uuidRec := "11111111-2222-4333-8444-555555555555"
	minted := &models.MintedShape{Rule: "app-id", MintedForm: models.MintedForm{MinLen: 36, MaxLen: 36}}
	bareBind := models.MockVariable{
		Recorded: uuidRec,
		Bind:     "body.appId",
		Use:      []string{"body.appId", "body.delta.appId"},
		ByForm:   map[string]models.ClockOffset{"body.appId": {Res: time.Second}, "body.delta.appId": {Res: time.Second}},
	}
	strictBind := models.MockVariable{
		Recorded: uuidRec,
		Bind:     "body.appId",
		Format:   models.VariableFormatUUID4,
		Minted:   minted,
	}
	useOnly := models.MockVariable{
		Recorded: uuidRec,
		Use:      []string{"body.appId", "body.extra"},
		ByForm:   map[string]models.ClockOffset{"body.appId": {Res: time.Second}},
	}

	// Both bind orderings preserve Format and strip Bind from Use/ByForm;
	// Minted stays with the first bind (matching models.MergeVariables).
	for i, pair := range [][2]models.MockVariable{{bareBind, strictBind}, {strictBind, bareBind}} {
		got := MergeVariable(pair[0], pair[1])
		if got.Format != models.VariableFormatUUID4 {
			t.Fatalf("case %d: MergeVariable lost Format: %+v", i, got)
		}
		if i == 0 && got.Minted != nil {
			t.Fatalf("case 0: bareBind first should keep nil Minted: %+v", got.Minted)
		}
		if i == 1 && (got.Minted == nil || got.Minted.Rule != "app-id") {
			t.Fatalf("case 1: strictBind first lost Minted: %+v", got)
		}
		if i == 1 && got.Minted == minted {
			t.Fatalf("case 1: MergeVariable(strictBind, bareBind) aliased Minted pointer instead of cloning")
		}
		if !reflect.DeepEqual(got.Use, []string{"body.delta.appId"}) {
			t.Fatalf("case %d: MergeVariable Use = %v; want [body.delta.appId] (Bind must not remain in Use)", i, got.Use)
		}
		if _, hasBind := got.ByForm["body.appId"]; hasBind {
			t.Fatalf("case %d: MergeVariable kept Bind place in ByForm: %+v", i, got.ByForm)
		}
		if _, hasOther := got.ByForm["body.delta.appId"]; !hasOther {
			t.Fatalf("case %d: MergeVariable dropped non-Bind ByForm entry: %+v", i, got.ByForm)
		}
	}

	// Use-only merged with strict bind clones Minted, preserves Format, and strips Bind from Use/ByForm.
	got := MergeVariable(useOnly, strictBind)
	if got.Bind != "body.appId" || got.Format != models.VariableFormatUUID4 || got.Minted == nil || got.Minted.Rule != "app-id" {
		t.Fatalf("MergeVariable(useOnly, strictBind) = %+v; want Bind, Format, and Minted", got)
	}
	if got.Minted == minted {
		t.Fatalf("MergeVariable(useOnly, strictBind) aliased Minted pointer instead of cloning")
	}
	if !reflect.DeepEqual(got.Use, []string{"body.extra"}) {
		t.Fatalf("MergeVariable(useOnly, strictBind) Use = %v; want [body.extra]", got.Use)
	}
	if len(got.ByForm) != 0 {
		t.Fatalf("MergeVariable(useOnly, strictBind) ByForm = %+v; want empty", got.ByForm)
	}
}

func TestRunTakesPlaces_UnifiesCompetingRunsPreservesFormatAndAvoidsBindUseOverlap(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	const uuidRec = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

	// Scenario 1: TestB binds own uuid4 variable `appId` at mock-0 (Format: uuid4)
	// and uses it at mock-1. TestC binds `run-z` at mock-0 (bare Format: "") and
	// TestE binds `run-a` at mock-1 (bare Format: "").
	// RunTakesPlaces must:
	//  - unify `run-z` and `run-a` into `run-a` across ALL states (including TestC),
	//  - preserve Format: uuid4 on mock-0 after FoldLearned+MergeLearned regardless of map order,
	//  - leave zero Bind/Use overlap on mock-1 (Bind: path1, Use: nil),
	//  - leave exactly ONE variable (`run-a`) at mock-0.
	states := map[string]models.MockState{
		"mock-0": {
			Name: "mock-0",
			Variables: models.MockVariables{
				"appId": {Recorded: uuidRec, Bind: "body.appId", Format: models.VariableFormatUUID4},
			},
		},
		"mock-1": {
			Name: "mock-1",
			Variables: models.MockVariables{
				"appId": {Recorded: uuidRec, Use: []string{"path1"}},
			},
			Binds: map[string]models.MockVariables{
				"mock-0": {"appId": {Recorded: uuidRec, Bind: "body.appId", Format: models.VariableFormatUUID4}},
			},
		},
		"mock-2": {
			Name: "mock-2",
			Variables: models.MockVariables{
				"run-z": {Recorded: uuidRec, Use: []string{"path2"}},
			},
			Binds: map[string]models.MockVariables{
				"mock-0": {"run-z": {Recorded: uuidRec, Bind: "body.appId"}},
			},
		},
		"mock-3": {
			Name: "mock-3",
			Variables: models.MockVariables{
				"run-a": {Recorded: uuidRec, Use: []string{"path3"}},
			},
			Binds: map[string]models.MockVariables{
				"mock-1": {"run-a": {Recorded: uuidRec, Bind: "path1"}},
			},
		},
	}
	owner := map[string]string{
		"mock-0": "TestB",
		"mock-1": "TestB",
		"mock-2": "TestC",
		"mock-3": "TestE",
	}
	testOf := func(m string) string { return owner[m] }

	for iter := 0; iter < 20; iter++ {
		out, taken := RunTakesPlaces(states, testOf)
		wantTaken := []Taken{{Test: "TestB", Own: "appId", Run: "run-a", Mock: "mock-1", Place: "path1"}}
		if !reflect.DeepEqual(taken, wantTaken) {
			t.Fatalf("iter %d: taken = %+v; want %+v", iter, taken, wantTaken)
		}
		// TestC's mock-2 must also be unified from run-z to run-a so mock-0 never gets two variables.
		if _, stale := out["mock-2"].Variables["run-z"]; stale {
			t.Fatalf("iter %d: mock-2 still references stale run-z: %+v", iter, out["mock-2"].Variables)
		}
		if _, ok := out["mock-2"].Variables["run-a"]; !ok {
			t.Fatalf("iter %d: mock-2 missing unified run-a: %+v", iter, out["mock-2"].Variables)
		}
		withLearning, binds := FoldLearned(out)
		m0 := &models.Mock{Name: "mock-0"}
		_ = MergeLearned(m0, withLearning["mock-0"], binds["mock-0"])
		if len(m0.Spec.Variables) != 1 {
			t.Fatalf("iter %d: mock-0 has %d variables (%+v); want 1 unified run-a", iter, len(m0.Spec.Variables), m0.Spec.Variables)
		}
		v0, ok := m0.Spec.Variables["run-a"]
		if !ok || v0.Bind != "body.appId" || v0.Format != models.VariableFormatUUID4 {
			t.Fatalf("iter %d: mock-0 run-a = %+v; want Bind=body.appId Format=%q", iter, v0, models.VariableFormatUUID4)
		}
		m1 := &models.Mock{Name: "mock-1"}
		_ = MergeLearned(m1, withLearning["mock-1"], binds["mock-1"])
		v1, ok := m1.Spec.Variables["run-a"]
		if !ok || v1.Bind != "path1" || len(v1.Use) != 0 {
			t.Fatalf("iter %d: mock-1 run-a = %+v; want Bind=path1 and empty Use (no Bind/Use overlap)", iter, v1)
		}
	}

	// Scenario 2: Two competing run-* binds at the SAME place with no test-own
	// variable are deterministically unified to the lesser run-* name, and
	// declared variables at the same place are never renamed or promoted.
	samePlace := map[string]models.MockState{
		"mock-0": {
			Name: "mock-0",
			Variables: models.MockVariables{
				"declVar": {Recorded: uuidRec, Bind: "body.appId", Source: models.VariableSourceDeclared},
			},
		},
		"mock-1": {
			Name: "mock-1",
			Variables: models.MockVariables{
				"run-z": {Recorded: uuidRec, Use: []string{"p1"}},
			},
			Binds: map[string]models.MockVariables{
				"mock-0": {"run-z": {Recorded: uuidRec, Bind: "body.appId"}},
			},
		},
		"mock-2": {
			Name: "mock-2",
			Variables: models.MockVariables{
				"run-b": {Recorded: uuidRec, Use: []string{"p2"}},
			},
			Binds: map[string]models.MockVariables{
				"mock-0": {"run-b": {Recorded: uuidRec, Bind: "body.appId"}},
			},
		},
	}
	sameOwner := map[string]string{"mock-0": "TestA", "mock-1": "TestB", "mock-2": "TestC"}
	for iter := 0; iter < 20; iter++ {
		out, taken := RunTakesPlaces(samePlace, func(m string) string { return sameOwner[m] })
		if len(taken) != 0 {
			t.Fatalf("iter %d: declared var was wrongly taken: %+v", iter, taken)
		}
		if _, ok := out["mock-0"].Variables["declVar"]; !ok {
			t.Fatalf("iter %d: declared var was renamed/dropped: %+v", iter, out["mock-0"].Variables)
		}
		if _, stale := out["mock-1"].Variables["run-z"]; stale {
			t.Fatalf("iter %d: competing run-z not unified to run-b: %+v", iter, out["mock-1"])
		}
		if _, binds := FoldLearned(out); len(binds["mock-0"]) != 1 || binds["mock-0"]["run-b"].Bind != "body.appId" {
			t.Fatalf("iter %d: mock-0 binds = %+v; want single run-b bind", iter, binds["mock-0"])
		}
	}

	// Scenario 3: Direct st.Variables run-* bind (not only st.Binds) takes an
	// earlier test's own variable at the same place.
	directRun := map[string]models.MockState{
		"mock-0": {
			Name: "mock-0",
			Variables: models.MockVariables{
				"run-direct": {Recorded: uuidRec, Bind: "body.appId"},
				"ownId":      {Recorded: uuidRec, Use: []string{"body.appId"}},
			},
		},
	}
	outDirect, takenDirect := RunTakesPlaces(directRun, func(string) string { return "TestA" })
	if len(takenDirect) != 1 || takenDirect[0].Own != "ownId" || takenDirect[0].Run != "run-direct" {
		t.Fatalf("direct st.Variables run-* bind taken = %+v; want ownId -> run-direct", takenDirect)
	}
	if got := outDirect["mock-0"].Variables["run-direct"]; got.Bind != "body.appId" || len(got.Use) != 0 {
		t.Fatalf("direct run-* merged var = %+v; want Bind=body.appId, Use=[]", got)
	}

	// Scenario 4: 3-test run-* Use-meets-Bind chain with no test-own variable
	// (including when the middle mock has empty testOf owner):
	// mock-1 uses run-appId at path1 (bound at mock-0:body.appId), while mock-2
	// binds run-path1 at mock-1:path1. RunTakesPlaces must unify run-path1 into
	// run-appId so mock-1 never ends up declaring path1 under two run-* names.
	runChain := map[string]models.MockState{
		"mock-0": {Name: "mock-0"},
		"mock-1": {
			Name: "mock-1",
			Variables: models.MockVariables{
				"run-appId": {Recorded: uuidRec, Use: []string{"path1"}},
			},
			Binds: map[string]models.MockVariables{
				"mock-0": {"run-appId": {Recorded: uuidRec, Bind: "body.appId", Format: models.VariableFormatUUID4}},
			},
		},
		"mock-2": {
			Name: "mock-2",
			Variables: models.MockVariables{
				"run-path1": {Recorded: uuidRec, Use: []string{"path2"}},
			},
			Binds: map[string]models.MockVariables{
				"mock-1": {"run-path1": {Recorded: uuidRec, Bind: "path1"}},
			},
		},
	}
	for iter := 0; iter < 20; iter++ {
		out, taken := RunTakesPlaces(runChain, func(m string) string {
			if m == "mock-1" {
				return ""
			}
			return "TestX"
		})
		if len(taken) != 0 {
			t.Fatalf("iter %d: run chain produced unexpected taken: %+v", iter, taken)
		}
		if _, stale := out["mock-2"].Variables["run-path1"]; stale {
			t.Fatalf("iter %d: run-path1 not unified into run-appId on mock-2: %+v", iter, out["mock-2"].Variables)
		}
		if _, ok := out["mock-2"].Variables["run-appId"]; !ok {
			t.Fatalf("iter %d: mock-2 missing unified run-appId: %+v", iter, out["mock-2"].Variables)
		}
		withLearning, binds := FoldLearned(out)
		m1 := &models.Mock{Name: "mock-1"}
		_ = MergeLearned(m1, withLearning["mock-1"], binds["mock-1"])
		if len(m1.Spec.Variables) != 1 {
			t.Fatalf("iter %d: mock-1 has %d variables (%+v); want 1 unified run-appId", iter, len(m1.Spec.Variables), m1.Spec.Variables)
		}
		v1, ok := m1.Spec.Variables["run-appId"]
		if !ok || v1.Bind != "path1" || len(v1.Use) != 0 {
			t.Fatalf("iter %d: mock-1 run-appId = %+v; want Bind=path1, Use=[]", iter, v1)
		}
	}
}
