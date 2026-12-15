package http

import (
	"fmt"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// RequestPlace is the value live, a client test's request that pairs with
// the request rec its test case recorded, holds at place, the bind place of
// a variable of the test there (models.ClientCaseBind), read as this replay
// reads a variable's bind place in a call's request (readDecls,
// reqView.read): rec decides how the place reads (variables.ReadPlace), and
// must hold the variable's recorded value there. why says, where it gives no
// value, why: the place does not read, rec holds another value there, or
// live holds none (or an empty one, which binds no variable: emptyBind).
func RequestPlace(rec, live *models.HTTPReq, place, recorded string) (value, why string) {
	value, _, _, _, why = RequestPlaceLeaf(rec, live, place, recorded)
	return value, why
}

// RequestPlaceLeaf is RequestPlace along with the recorded and live leaves at
// place and whether place addresses a whole scalar leaf (as opposed to a word
// inside a text). Callers use recLeaf, liveLeaf, and whole to detect values
// read from the test process's patched clock (learn.Tracker.TestClockBindForm).
func RequestPlaceLeaf(rec, live *models.HTTPReq, place, recorded string) (value string, recLeaf, liveLeaf learn.Leaf, whole bool, why string) {
	if rec == nil || live == nil {
		return "", learn.Leaf{}, learn.Leaf{}, false, "keploy holds no copy of it"
	}
	a, err := variables.ReadPlace(place, variables.InRequest(rec))
	if err != nil {
		return "", learn.Leaf{}, learn.Leaf{}, false, fmt.Sprintf("its place %s does not read: %v", place, err)
	}
	vp := varPlace{raw: place, place: a.Place, at: a}
	r, rok := recordedView(rec)
	l, lok := recordedView(live)
	if !rok || !lok {
		return "", learn.Leaf{}, learn.Leaf{}, false, "its URL does not parse"
	}
	rh, ok := r.read(vp)
	if !ok || !variables.SameValue(recorded, rh.value, rh.number()) {
		return "", learn.Leaf{}, learn.Leaf{}, false, fmt.Sprintf("its recording does not hold the variable's recorded value %q at %s", recorded, place)
	}
	lh, ok := l.read(vp)
	if !ok || lh.empty() {
		return "", learn.Leaf{}, learn.Leaf{}, false, fmt.Sprintf("it holds no value at %s this run", place)
	}
	rt, lt := learn.String, learn.String
	if rh.number() {
		rt = learn.Number
	}
	if lh.number() {
		lt = learn.Number
	}
	whole = vp.whole()
	if !whole && vp.at.Word == 0 && len(vp.at.Steps) == 0 {
		if rl, rok := r.leaf(a.Place); rok && rl.value == rh.value {
			if ll, lok := l.leaf(a.Place); lok && ll.value == lh.value {
				whole = true
			}
		}
	}
	return lh.value, learn.Leaf{Path: place, Type: rt, Value: rh.value}, learn.Leaf{Path: place, Type: lt, Value: lh.value}, whole, ""
}
