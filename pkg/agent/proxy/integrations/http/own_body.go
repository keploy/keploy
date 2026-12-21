package http

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// DiffBothWays compares the recorded and the live HTTP request body both
// ways (mocknoise.BothWaysDiffer). JSON bodies (both as pkg.IsJSON reads
// them, the branch Diff takes) are compared whole
// (matcher.DecodedJSONFieldsDiffering): a field only one side holds, an
// array of another length or with another element anywhere, differs.
// Form-urlencoded bodies are compared key by key as Diff compares them
// (formReqBodyNoise), and a key only the live body holds (formKeysOnlyLive)
// differs too, each key's drift named by its decoded name, as the strict
// comparison names it, so the noise entry a report names for it is one
// keploy reads as covering it. Any other body has no fields to compare
// (comparable false).
func (httpNoiseAdapter) DiffBothWays(m *models.Mock, recorded, live *mocknoise.JSONBody, known map[string][]string, typeStrict map[string]struct{}, valIsNoise func(string) bool) (map[string][]string, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, false
	}
	rv, lv, asJSON, asForm := bodiesCompared(m, recorded, live)
	switch {
	case asJSON:
		var out map[string][]string
		for _, p := range matcher.DecodedJSONFieldsDiffering(rv, lv, known, typeStrict, valIsNoise) {
			if out == nil {
				out = map[string][]string{}
			}
			if p == "" {
				// The two are not the same kind of document: no field
				// of either names where they differ.
				out["body"] = nil
				continue
			}
			out["body."+p] = []string{}
		}
		return out, true
	case asForm:
		rec, call := string(recorded.Raw()), string(live.Raw())
		prefixed := mocknoise.AddBodyPrefix(known)
		out := formReqBodyNoise(rec, call, prefixed, valIsNoise, true)
		for k, v := range formKeysOnlyLive(rec, call, prefixed) {
			if out == nil {
				out = map[string][]string{}
			}
			out[k] = v
		}
		return out, true
	default:
		return nil, false
	}
}

// bodiesCompared is how DiffBothWays compares recorded and live, m's
// recorded request body (m records a request) and the call's: as JSON
// documents where both decode as JSON (asJSON, rv and lv their decoded
// values), else as forms where m's recorded request is form-urlencoded
// (asForm), else not at all.
func bodiesCompared(m *models.Mock, recorded, live *mocknoise.JSONBody) (rv, lv any, asJSON, asForm bool) {
	rv, rok := recorded.Decoded()
	lv, lok := live.Decoded()
	if rok && lok {
		return rv, lv, true, false
	}
	return nil, nil, false, isFormURLEncoded(m.Spec.HTTPReq.Header)
}

// sides is which of two request bodies, a recording's and a call's, holds a
// field the other does not: onlyRecorded, onlyLive, or both (each holds it
// in an element of an array where the other's lacks it).
type sides uint8

const (
	onlyRecorded sides = 1 << iota
	onlyLive
)

// kind is the MockFieldDiffKind a miss names a field s's sides hold by: a
// field only the recording holds is missing in the live call, one only the
// call holds is missing in the recording, and one each holds where the
// other does not, or both hold, differs in value.
func (s sides) kind() models.MockFieldDiffKind {
	switch s {
	case onlyRecorded:
		return models.DiffKindMissingInLive
	case onlyLive:
		return models.DiffKindMissingInMock
	}
	return models.DiffKindValueChanged
}

// fieldsOnOneSide names, "body."-prefixed as DiffBothWays names drift, the
// fields only one of recorded and live, m's recorded request body and the
// call's, holds, by the side that holds each, read with no noise and
// compared as DiffBothWays compares the two (bodiesCompared): JSON fields
// as matcher.DecodedJSONFieldsOnOneSide names them, or form keys whose
// decoded name (formKeyName) the other form holds by no key, by that name,
// as DiffBothWays names a form key's drift. None where the two have no
// fields to compare.
func fieldsOnOneSide(m *models.Mock, recorded, live *mocknoise.JSONBody) map[string]sides {
	rv, lv, asJSON, asForm := bodiesCompared(m, recorded, live)
	out := map[string]sides{}
	switch {
	case asJSON:
		onlyRec, onlyCall := matcher.DecodedJSONFieldsOnOneSide(rv, lv)
		for _, p := range onlyRec {
			out["body."+p] |= onlyRecorded
		}
		for _, p := range onlyCall {
			out["body."+p] |= onlyLive
		}
	case asForm:
		formKeysOnOneSide(string(recorded.Raw()), string(live.Raw()), out, onlyRecorded)
		formKeysOnOneSide(string(live.Raw()), string(recorded.Raw()), out, onlyLive)
	}
	return out
}

// formKeysOnOneSide adds to out, as held by side, the decoded name
// (formKeyName) of each key the form body holds that other, the other form,
// holds by no key that decodes to it, as DiffBothWays names a form key's
// drift.
func formKeysOnOneSide(body, other string, out map[string]sides, side sides) {
	names := map[string]bool{}
	for _, k := range formRawKeys(other) {
		names[formKeyName(k)] = true
	}
	for _, k := range formRawKeys(body) {
		if !names[formKeyName(k)] {
			out["body."+formKeyName(k)] |= side
		}
	}
}

// formKeysOnlyLive is the drift ("body."-prefixed, known so too) of the
// keys the live form body holds that rec, the recorded one, holds by no key
// that decodes to the same name (formKeyName), each named by that name, as
// formReqBodyNoise names a key by name. A key an entry with no patterns
// names is no drift, as formReqBodyNoise skips one: as written, or by its
// decoded name as the strict comparison reads a key only the live body
// holds (formKeyExcused). nil when there is none.
func formKeysOnlyLive(rec, live string, known map[string][]string) map[string][]string {
	recNames := map[string]bool{}
	for _, k := range formRawKeys(rec) {
		recNames[formKeyName(k)] = true
	}
	excused := formKeyExcused(known)
	var out map[string][]string
	for _, k := range formRawKeys(live) {
		if recNames[formKeyName(k)] {
			continue
		}
		if pats, ok := known["body."+k]; ok && len(pats) == 0 || excused(k, true) {
			continue
		}
		if out == nil {
			out = map[string][]string{}
		}
		out["body."+formKeyName(k)] = []string{}
	}
	return out
}

// formRawKeys are a form body's keys as written, in body order, a repeated
// key as often as it is written, split as formReqBodyNoise splits them.
func formRawKeys(body string) []string {
	var out []string
	for _, seg := range strings.Split(body, "&") {
		if seg == "" {
			continue
		}
		if i := strings.IndexByte(seg, '='); i >= 0 {
			seg = seg[:i]
		}
		out = append(out, seg)
	}
	return out
}

// ownBodies keeps, for sameCallBodies, each recording's request body as
// the recording holds it, its print (ownRead.printOf) and, once a
// comparison has read it whole, that read (ownRead.json), so a call that
// reaches the fuzzy fallback reads only its own body, not every
// recording's again, however large the pool. A recording is kept by a weak
// pointer to it (weak.Make), which is the same for each read of the
// recording while a store holds it and keeps nothing alive, beside the body
// it was read from: a recording whose body is not that one is read again.
// What is kept of a recording goes when the recording does: the runtime
// calls forget once nothing holds the recording (runtime.AddCleanup), so
// the reads of a test set the store let go of are let go of with it, and
// the recordings a store holds are each read once, never again per call.
// Safe for concurrent use: a kept read is only read, and a print or a
// whole read is published whole (atomic.Pointer).
type ownBodies struct {
	mu sync.Mutex
	of map[weak.Pointer[models.Mock]]ownBody
}

type ownBody struct {
	body string
	read *ownRead
}

// ownRead is a recording's request body (body) and, once a comparison needed
// it, the body read whole (json).
type ownRead struct {
	body  string
	whole atomic.Pointer[mocknoise.JSONBody]
}

// ownBodyReads counts the recorded bodies read (decoded): one to print a
// recording, and one, kept, the first time a comparison reads it whole, so
// a row can count that neither grows with the calls.
var ownBodyReads atomic.Int64

// noRead is the read of a recording of no request: it holds no body.
var noRead = &ownRead{}

// read is m's recorded request body as ownBodies keeps it (false: m
// records no request, and its read is noRead).
func (o *ownBodies) read(m *models.Mock) (*ownRead, bool) {
	if m.Spec.HTTPReq == nil {
		return noRead, false
	}
	body, key := m.Spec.HTTPReq.EffectiveBody(), weak.Make(m)
	o.mu.Lock()
	defer o.mu.Unlock()
	b, kept := o.of[key]
	if kept && b.body == body {
		return b.read, true
	}
	if o.of == nil {
		o.of = map[weak.Pointer[models.Mock]]ownBody{}
	}
	read := &ownRead{body: body}
	o.of[key] = ownBody{body: body, read: read}
	if !kept {
		// One cleanup for each recording kept: a body read again replaces
		// what is kept under the key the cleanup forgets.
		runtime.AddCleanup(m, o.forget, key)
	}
	return read, true
}

// forget lets go of what o keeps of the recording key points to, which
// nothing holds any more.
func (o *ownBodies) forget(key weak.Pointer[models.Mock]) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.of, key)
}

// json is r's body read whole (mocknoise.NewReadJSONBody), read the first
// time a comparison needs it and kept; nil for noRead, which holds none.
// Two calls that read it at once may each read it: the two reads are the
// same, and either is kept.
func (r *ownRead) json() *mocknoise.JSONBody {
	if r == noRead {
		return nil
	}
	if j := r.whole.Load(); j != nil {
		return j
	}
	ownBodyReads.Add(1)
	j := mocknoise.NewReadJSONBody([]byte(r.body))
	r.whole.Store(j)
	return j
}
