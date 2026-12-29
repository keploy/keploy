package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/matcher"
	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/protoschema"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// THE PROTO FILES NEVER DECIDE A gRPC VERDICT.
//
// --proto-file/--proto-dir/--proto-include (test.protoFile/protoDir/
// protoInclude) used to turn both bodies into JSON and compare that. protojson
// does not print a field the descriptor does not define, and the matcher
// forgives a length difference when the decoded data is identical, so a
// change in such a field -- a stale proto, a field the branch removed, a type
// the proto no longer matches, an optional field going from unset to zero --
// passed. Without protos the same change failed: giving protos made the
// comparison weaker.
//
// Now the bodies are always compared as recorded (protoscope, by field
// number). A schema only (a) translates noise written by field name into the
// field-number paths that comparison applies, so a rule on `created_at` keeps
// working, (b) says which repeated fields are maps (compared in any order),
// (c) lets a body difference be graded as a JSON one, and (d) shows a failed
// test's bodies with field names (Result.GrpcDecode).
//
// EACH SIDE HAS ITS OWN SCHEMA FOR DISPLAY. The recorded body was produced by
// the release it was recorded on; the new one by the code under test. With a
// schema source (cloud replay sets one: GrpcSchemaSource), the recorded side
// is shown with the schema uploaded for its release, and the new side with the
// run's local protos or, without them, the schema uploaded for the release
// being replayed. A recorded release with no upload shows both sides as
// recorded and says so, never a guess from another release. Without a source
// (a plain keploy test) the run's local protos read both, as before.
//
// NOISE, MAP FIELDS AND GRADING READ ONE SCHEMA: the recorded release's, or,
// when nothing was uploaded for it (or it does not define the method), the
// run's own protos, which the run's noise was written against -- what such a
// run read before uploads existed. Never the release under test's.

// GrpcSchemaSource supplies schemas uploaded per release. Cloud replay sets
// one (SetGrpcSchemaSource); a plain keploy test has none. The replay keeps a
// schema it is given for the run, and asks again where it was given none, so
// a source should answer repeated asks from what it knows (reading again
// only what may have failed for a passing reason).
type GrpcSchemaSource interface {
	// RecordedSchema is the schema uploaded for the release testSetID was
	// recorded on, with its label ("release:<image ref>"). A nil schema comes
	// with a note saying why (none uploaded for that release, the set names
	// no release), shown to the user as given.
	RecordedSchema(ctx context.Context, testSetID string) (schema *protoschema.Schema, label, note string)
	// TargetSchema is the schema uploaded for the release being replayed,
	// used for the new side when the run has no local protos. A nil schema
	// may come with a note saying why (none uploaded for that release),
	// shown to the user as given; "" when the run names no such release.
	TargetSchema(ctx context.Context) (schema *protoschema.Schema, label, note string)
}

// SetGrpcSchemaSource gives the replay the schemas uploaded per release.
func (r *Replayer) SetGrpcSchemaSource(src GrpcSchemaSource) { r.grpcSchemas.source = src }

// grpcSchemas caches what a run resolves: the local schema per method, and
// the source's schemas per test set and for the target.
type grpcSchemas struct {
	source GrpcSchemaSource

	mu       sync.Mutex
	local    map[string]*protoschema.Schema // per method; nil value: unresolved
	recorded map[string]recordedSchema      // per test set
	target   *recordedSchema
	// warned holds the refused noise entries already said (firstRefusal).
	warned sync.Map
	// walks holds each schema and method's walkSchema (walk).
	walks sync.Map
}

// firstRefusal reports whether these refused noise entries were not yet
// said for this method in this run.
func (g *grpcSchemas) firstRefusal(method string, keys []string) bool {
	return g.firstWarning(method + "\x00" + strings.Join(keys, "\x00"))
}

// firstWarning reports whether a warning keyed so was not yet said in this
// run (the comparison's invalid noise patterns use it: WithWarnOnce).
func (g *grpcSchemas) firstWarning(key string) bool {
	_, seen := g.warned.LoadOrStore(key, true)
	return !seen
}

type recordedSchema struct {
	schema *protoschema.Schema
	label  string
	note   string
}

// grpcProtoView is the schema each side of one test case is read with.
type grpcProtoView struct {
	method string

	expected      *protoschema.Schema
	expectedLabel string
	actual        *protoschema.Schema
	actualLabel   string
	// note says why the recorded side has no schema, for the report;
	// actualNote why the new side has none.
	note       string
	actualNote string
	// noiseSchemas are what the run's noise names, map fields and grading are
	// read with, in order, for the first that defines the method: the
	// recorded release's schema, then the run's own protos, the ones its
	// noise was written against (as a run read them before uploads existed).
	// Never the release under test's. They never decide how a body is shown:
	// a recorded release with no schema is shown as recorded, never with
	// another release's names.
	noiseSchemas []*protoschema.Schema
}

func (r *Replayer) protosConfigured() bool {
	return r.config.Test.ProtoFile != "" || r.config.Test.ProtoDir != "" || len(r.config.Test.ProtoInclude) > 0
}

// grpcProtoViewFor resolves the schemas tc's bodies are read with, or nil
// when the run has neither local protos nor a schema source.
func (r *Replayer) grpcProtoViewFor(tc *models.TestCase, testSetID string) *grpcProtoView {
	if tc == nil {
		return nil
	}
	src := r.grpcSchemas.source
	if src == nil && !r.protosConfigured() {
		return nil
	}
	method := tc.GrpcReq.Headers.PseudoHeaders[":path"]
	if method == "" {
		return nil
	}
	v := &grpcProtoView{method: method}
	local := r.localSchema(method)
	ctx := context.Background()
	if src != nil {
		rec := r.recordedSchemaFor(ctx, testSetID)
		v.expected, v.expectedLabel, v.note = rec.schema, rec.label, rec.note
		if local != nil {
			v.actual, v.actualLabel = local, "local"
		} else if t := r.targetSchema(ctx); t.schema != nil {
			v.actual, v.actualLabel = t.schema, t.label
		} else {
			v.actualNote = t.note
		}
		// A run with its own protos and no upload for the recorded release
		// (or one that does not define this method) keeps the noise it had
		// before uploads existed.
		v.noiseSchemas = nonNilSchemas(rec.schema, local)
	} else if local != nil {
		v.expected, v.expectedLabel = local, "local"
		v.actual, v.actualLabel = local, "local"
		v.noiseSchemas = nonNilSchemas(local)
	}
	if v.expected == nil && v.actual == nil && v.note == "" {
		return nil
	}
	return v
}

func nonNilSchemas(schemas ...*protoschema.Schema) []*protoschema.Schema {
	var out []*protoschema.Schema
	for _, s := range schemas {
		if s != nil {
			out = append(out, s)
		}
	}
	return out
}

func (r *Replayer) localSchema(method string) *protoschema.Schema {
	if !r.protosConfigured() {
		return nil
	}
	r.grpcSchemas.mu.Lock()
	defer r.grpcSchemas.mu.Unlock()
	if r.grpcSchemas.local == nil {
		r.grpcSchemas.local = map[string]*protoschema.Schema{}
	}
	if s, seen := r.grpcSchemas.local[method]; seen {
		return s
	}
	pc := models.ProtoConfig{
		ProtoFile:    r.config.Test.ProtoFile,
		ProtoDir:     r.config.Test.ProtoDir,
		ProtoInclude: r.config.Test.ProtoInclude,
		RequestURI:   method,
	}
	var s *protoschema.Schema
	if _, files, err := utils.GetProtoMessageDescriptor(context.Background(), r.logger, pc); err == nil {
		s, err = protoschema.FromFileDescriptors(files)
		if err != nil {
			r.logger.Warn("the run's proto files could not be loaded; gRPC bodies of this method are shown and noised by field number only",
				zap.String("method", method), zap.Error(err))
			s = nil
		}
	} else {
		r.logger.Warn("the proto files given for this run do not describe this gRPC method, so its bodies are shown and noised by field number only",
			zap.String("method", method), zap.Error(err))
	}
	r.grpcSchemas.local[method] = s
	return s
}

func (r *Replayer) recordedSchemaFor(ctx context.Context, testSetID string) recordedSchema {
	r.grpcSchemas.mu.Lock()
	if rs, ok := r.grpcSchemas.recorded[testSetID]; ok {
		r.grpcSchemas.mu.Unlock()
		return rs
	}
	r.grpcSchemas.mu.Unlock()
	s, label, note := r.grpcSchemas.source.RecordedSchema(ctx, testSetID)
	rs := recordedSchema{schema: s, label: label, note: note}
	// Only a schema is kept: with none, the source is asked again for the
	// next test, and it decides whether to read again (a transient failure)
	// or answer from what it already knows.
	if s != nil {
		r.grpcSchemas.mu.Lock()
		if r.grpcSchemas.recorded == nil {
			r.grpcSchemas.recorded = map[string]recordedSchema{}
		}
		r.grpcSchemas.recorded[testSetID] = rs
		r.grpcSchemas.mu.Unlock()
	}
	return rs
}

func (r *Replayer) targetSchema(ctx context.Context) recordedSchema {
	r.grpcSchemas.mu.Lock()
	if t := r.grpcSchemas.target; t != nil {
		r.grpcSchemas.mu.Unlock()
		return *t
	}
	r.grpcSchemas.mu.Unlock()
	s, label, note := r.grpcSchemas.source.TargetSchema(ctx)
	t := &recordedSchema{schema: s, label: label, note: note}
	if s != nil { // as recordedSchemaFor: only a schema is kept
		r.grpcSchemas.mu.Lock()
		r.grpcSchemas.target = t
		r.grpcSchemas.mu.Unlock()
	}
	return *t
}

// noiseMessage is the response descriptor noise names are read against, and
// the schema it is from: the first of noiseSchemas that defines the method.
func (v *grpcProtoView) noiseMessage() protoreflect.MessageDescriptor {
	_, md := v.noiseSchema()
	return md
}

func (v *grpcProtoView) noiseSchema() (*protoschema.Schema, protoreflect.MessageDescriptor) {
	if v == nil {
		return nil, nil
	}
	for _, s := range v.noiseSchemas {
		if _, resp, err := s.MessageTypes(v.method); err == nil {
			return s, resp
		}
	}
	return nil, nil
}

// withNameNoiseAsFieldNumbers returns a copy of tc whose noise also names, by
// field-number path, every body field the configured noise (the run's global
// and test-set noise, then the test case's own, which wins) names by field
// name. tc itself is not changed.
//
// A key with value patterns is translated only for a field whose recorded
// text is the value a pattern was written against (patternReadable): an enum
// is recorded as its number and a message as its fields, so a pattern written
// for "SHIPPED" or an RFC3339 timestamp would read something else entirely.
// Such keys are left untranslated, and said once per method.
func (r *Replayer) withNameNoiseAsFieldNumbers(tc *models.TestCase, view *grpcProtoView, testSetID string) *models.TestCase {
	return r.withNumberNoise(tc, view, r.readNameNoise(tc, view, testSetID))
}

// withNumberNoise is withNameNoiseAsFieldNumbers with the noise already
// read.
func (r *Replayer) withNumberNoise(tc *models.TestCase, view *grpcProtoView, nn nameNoise) *models.TestCase {
	if len(nn.refused) > 0 && r.grpcSchemas.firstRefusal(view.method, nn.refused) {
		r.logger.Warn("these gRPC noise entries name a field whose recorded value a pattern cannot be matched against (an enum, message, bytes, bool, sint, float or fixed-width field) and carry value patterns; list the field without a pattern, or by its field-number path",
			zap.String("method", view.method), zap.Strings("noise", nn.refused))
	}
	if len(nn.added) == 0 {
		return tc
	}
	out := *tc
	out.Noise = make(map[string][]string, len(tc.Noise)+len(nn.added))
	for k, v := range tc.Noise {
		out.Noise[k] = v
	}
	// A key the test case spells in another case ("Body.8.1") stays too, and
	// wins: the matcher folds keys, keeping the smallest (SplitNoise).
	for k, v := range nn.added {
		if _, exists := out.Noise[k]; !exists {
			out.Noise[k] = v
		}
	}
	return &out
}

// nameNoise is the configured noise (the run's global and test-set noise,
// then the test case's own, which wins) that names a body field by field
// name, read with the schema (readNameNoise):
//   - added: each entry translated to its field-number key ("body.8.1");
//   - guards: each field an entry with value patterns holds, by field-number
//     path ("8.1"), with the entry as written ("body.createdAt.seconds"),
//     translated or not (Unapplied: a pattern on a field its recorded value
//     cannot be matched against, which then holds the field to no value). A
//     learner reads them off the compared row (grpc.WithNoiseGuards,
//     BodyResult.NoiseGuards) and leaves those fields to the entry's author.
//     A field the test case or the run also names by number is left to that
//     entry, which the matcher reports itself;
//   - refused: the entries with patterns left untranslated.
type nameNoise struct {
	placed  bool // a schema read the names (none: unplaced, the matcher says)
	added   map[string][]string
	guards  map[string]models.NoiseGuard
	refused []string
}

// readNameNoise reads nameNoise. A key with value patterns is translated
// only for a field whose recorded text is the value a pattern was written
// against (patternReadable): an enum is recorded as its number and a
// message as its fields, so a pattern written for "SHIPPED" or an RFC3339
// timestamp would read something else entirely.
func (r *Replayer) readNameNoise(tc *models.TestCase, view *grpcProtoView, testSetID string) nameNoise {
	if tc == nil || view == nil {
		return nameNoise{}
	}
	md := view.noiseMessage()
	if md == nil {
		return nameNoise{}
	}
	global := r.config.Test.GlobalNoise.Global
	if ts, ok := r.config.Test.GlobalNoise.Testsets[testSetID]; ok {
		global = LeftJoinNoise(global, ts)
	}
	tcBody, _, _ := matcher.SplitNoise(tc.Noise, r.logger)
	// SplitNoise folds a key's case; a guard names it as written.
	written := map[string]string{}
	for k := range tc.Noise {
		if rest, ok := strings.CutPrefix(strings.ToLower(k), "body."); ok {
			written[rest] = k
		}
	}
	nn := nameNoise{placed: true, added: map[string][]string{}, guards: map[string]models.NoiseGuard{}}
	translate := func(entries map[string][]string, spelled func(key string) string) {
		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, key := range keys {
			patterns := entries[key]
			num, fd, ok := fieldNumberPathOf(md, key)
			if !ok {
				continue
			}
			if hasPatterns(patterns) {
				unapplied := !patternReadable(fd)
				nn.guards[num] = models.NoiseGuard{Entry: spelled(key), Unapplied: unapplied}
				if unapplied {
					nn.refused = append(nn.refused, key)
					continue
				}
			} else {
				delete(nn.guards, num)
			}
			nn.added["body."+num] = patterns
		}
	}
	// First: the test case's own entries win below.
	translate(global["body"], func(key string) string { return "body." + key })
	translate(tcBody, func(key string) string {
		if k, ok := written[key]; ok {
			return k
		}
		return "body." + key
	})
	// A translated entry is compared under unless the test case names the
	// field by number in that very spelling ("body.8.1"), which then keeps
	// its own place (withNumberNoise): the guard is that entry, which the
	// matcher names itself. An entry left untranslated holds nothing, so a
	// guard by number in any spelling or source is the one that held the
	// field.
	byNumber := func(spellings ...string) bool {
		for _, entries := range []map[string][]string{tcBody, global["body"]} {
			for _, s := range spellings {
				if _, ok := entries[s]; ok {
					return true
				}
			}
		}
		return false
	}
	for num, g := range nn.guards {
		if g.Unapplied && byNumber(num, "decoded_data."+num) {
			delete(nn.guards, num)
			continue
		}
		if _, kept := written[num]; !g.Unapplied && kept {
			delete(nn.guards, num)
		}
	}
	return nn
}

func hasPatterns(patterns []string) bool {
	for _, p := range patterns {
		if p != "" {
			return true
		}
	}
	return false
}

// patternReadable says a field's recorded protoscope value is the value a
// pattern written for its JSON form reads: a string, or a plainly encoded
// integer. Not a bool (recorded as 0/1), a sint (zigzag-encoded, which the
// recorded text does not undo), a float or fixed-width value (whose text
// depends on protoscope guessing the type), an enum (its number), a message
// or group (its fields) or bytes.
func patternReadable(fd protoreflect.FieldDescriptor) bool {
	if fd == nil {
		return false
	}
	switch fd.Kind() {
	case protoreflect.StringKind, protoreflect.Int32Kind, protoreflect.Int64Kind,
		protoreflect.Uint32Kind, protoreflect.Uint64Kind:
		return true
	}
	return false
}

// fieldNumberPath translates a body noise key written by field name
// ("order.created_at", "items.0.price", "body.order.createdAt") into its
// field-number path ("3.7", "4.2"). Array indices name every element, as the
// field-number path does. A key that is already numeric, names a field the
// descriptor does not have, or reaches into a map by key is not translated.
func fieldNumberPath(md protoreflect.MessageDescriptor, key string) (string, bool) {
	p, _, ok := fieldNumberPathOf(md, key)
	return p, ok
}

// fieldNumberPathOf is fieldNumberPath that also returns the field the path
// ends at.
func fieldNumberPathOf(md protoreflect.MessageDescriptor, key string) (string, protoreflect.FieldDescriptor, bool) {
	key = strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(key), "body."), "decoded_data.")
	if key == "" {
		return "", nil, false
	}
	var nums []string
	var last protoreflect.FieldDescriptor
	cur := md
	// opaque: the last step named a field whose JSON keys are not field names
	// -- a map (its keys are entry keys) or a well-known type such as Struct.
	// A step past it names one entry, which a field-number path cannot: it
	// is refused rather than widened to the whole field.
	opaque := false
	// repeated: the last step named a list, whose next segment may be an index.
	repeated := false
	for _, seg := range strings.Split(key, ".") {
		if _, err := strconv.Atoi(seg); err == nil && repeated {
			repeated = false
			continue // an index into a list: every element
		}
		// A number anywhere else names no field here (inner.3, 6.name): it
		// is refused, never skipped onto another field or the whole one.
		if opaque || cur == nil {
			return "", nil, false
		}
		fd := fieldByLowerName(cur, seg)
		if fd == nil {
			return "", nil, false
		}
		last = fd
		nums = append(nums, strconv.Itoa(int(fd.Number())))
		repeated = fd.IsList()
		switch {
		case fd.IsMap(), fd.Message() != nil && protoschema.JSONIsNotItsFields(fd.Message().FullName()):
			cur, opaque = nil, true
		case fd.Message() != nil:
			cur = fd.Message()
		default:
			cur = nil
		}
	}
	if last == nil || len(nums) == 0 {
		return "", nil, false
	}
	return strings.Join(nums, "."), last, true
}

func fieldByLowerName(md protoreflect.MessageDescriptor, name string) protoreflect.FieldDescriptor {
	fields := md.Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if strings.ToLower(string(fd.Name())) == name || strings.ToLower(fd.JSONName()) == name {
			return fd
		}
	}
	return nil
}

// encodingOnlyNote is said when both sides decode to the same fields and
// values but the field-number comparison still failed.
const encodingOnlyNote = "the decoded fields are equal: the bodies differ only in how they are encoded (field order inside a list, packed vs unpacked repeated fields, a default value written explicitly), which the comparison of the recorded bytes sees"

// compareGRPCWithSchemas is the gRPC comparison both replay sites run. The
// verdict is the field-number comparison of the recorded bodies; the schemas
// only (a) translate noise written by field name into field numbers, (b) say
// which repeated fields are maps (compared in any order) and, with the
// recorded schema alone, which are repeated scalars (compared as their
// elements however packed: in any order when test.ignoreOrdering is on, in
// order when it is off, as a JSON array), (c) let a body
// difference be graded as a JSON one, and (d) show a failure's bodies with
// field names in Result.GrpcDecode.
//
// noPassLine prints no pass line (the test case does not pass, whatever the
// comparison says); failedOnItsOwn also keeps the additive auto-pass from
// passing it, as compareHTTPResp's caller does for HTTP: a template's place
// failed, or the test failed before its answer was compared.
func (r *Replayer) compareGRPCWithSchemas(tc *models.TestCase, actual *models.GrpcResp, testSetID string, emitFailureLogs, noPassLine, failedOnItsOwn bool) (bool, *models.Result) {
	failedElsewhere := noPassLine
	view := r.grpcProtoViewFor(tc, testSetID)
	nn := r.readNameNoise(tc, view, testSetID)
	compared := r.withNumberNoise(tc, view, nn)
	extra := []grpcMatcher.MatchOption{grpcMatcher.WithWarnOnce(r.grpcSchemas.firstWarning)}
	if nn.placed {
		extra = append(extra, grpcMatcher.WithNoiseGuards(nn.guards))
	}
	if grade, md := view.noiseSchema(); grade != nil {
		walked := r.grpcSchemas.walk(grade, view.method, md)
		extra = append(extra, grpcMatcher.WithUnorderedFieldSet(walked.mapSet))
		if grade == view.expected {
			// Only with the schema the recording was read with, as the
			// learner's shapes (FieldShapes): another one's repeated
			// scalar may have been a string when recorded. Its elements
			// compare however packed, in order or not as
			// test.ignoreOrdering says (keploy/enterprise#4091: the
			// user's ordering contract holds with protos as without).
			extra = append(extra, grpcMatcher.WithPackedFieldSet(walked.packed))
		}
		// Grading reads both sides with ONE schema, the one the noise is
		// read with, as the verdict compares them by field number: read with
		// two, a renamed field would look removed on one side and added on
		// the other. With no upload for the recorded release that is the
		// run's own protos, as a run graded before uploads existed. The
		// per-side schemas are for the display only.
		extra = append(extra, grpcMatcher.WithAssessmentDecoder(func(e, a string) (string, string, bool) {
			exp, err1 := decodeResponse(grade, view.method, e)
			act, err2 := decodeResponse(grade, view.method, a)
			if err1 != nil || err2 != nil {
				return "", "", false
			}
			return string(exp.JSON), string(act.JSON), true
		}))
	}
	// Compared quietly first: an answer that only gained fields passes, as
	// an HTTP one does (unless the test case failed on its own, a template
	// variable's place), and is said once as a pass, never as a failure
	// first. The console then gets one line: the pass, or the failure. The
	// quiet compare prints no pass line of its own (the matcher prints one
	// whenever it passes, logs or not): the switch below says it.
	pass, res := r.compareGRPCResp(compared, actual, testSetID, false, true, extra...)
	switch {
	case pass:
		if emitFailureLogs && !failedElsewhere {
			grpcMatcher.PrintPassLine(compared, r.logger, r.console)
			grpcMatcher.PrintMatchNotices(compared, res, r.logger, r.console)
		}
	case !failedOnItsOwn && r.autoPassGRPCResponseSchemaAddition(compared, actual, testSetID, res, extra...):
		pass = true
		if emitFailureLogs && !noPassLine {
			grpcMatcher.PrintPassLine(compared, r.logger, r.console)
		}
	case emitFailureLogs:
		pass, res = r.compareGRPCResp(compared, actual, testSetID, true, failedElsewhere, extra...)
	}
	// Assertions replace the comparison: their GrpcData row is their verdict,
	// not a comparison of the messages.
	r.showGrpcBodiesDecoded(res, view, tc.GrpcReq.AllMessages(), tc.GrpcResp.AllMessages(), actual.AllMessages(), tc.Noise, !grpcMatcher.AssertionsReplaceComparison(compared))
	if !pass && emitFailureLogs {
		r.printGrpcDecodedDiff(tc.Name, res)
	}
	return pass, res
}

// printGrpcDecodedDiff shows a failed gRPC test's differing message with
// field names on the console, after the comparison's own diff, which shows
// the bodies as recorded (protoscope, by field number). Without it a run with
// protos printed field numbers while triage and the report showed the same
// change by name (keploy/enterprise#3689). It is printed only when the
// messages are what failed (a GrpcData row that is not normal): a test that
// failed on its status or headers alone, its messages matching (a noised
// field may still differ), shows no message diff. Nor when the bodies were
// not decoded, or decode to the same JSON.
func (r *Replayer) printGrpcDecodedDiff(testCase string, res *models.Result) {
	if r.console == nil || res == nil || res.GrpcDecode == nil {
		return
	}
	bodyFailed := false
	for _, b := range res.BodyResult {
		// A row an assertion judged (NotCompared) compared no messages.
		bodyFailed = bodyFailed || (b.Type == models.GrpcData && !b.Normal && !b.NotCompared)
	}
	d := res.GrpcDecode
	if !bodyFailed || d.ExpectedJSON == "" || d.ActualJSON == "" || sameJSON([]byte(d.ExpectedJSON), []byte(d.ActualJSON)) {
		return
	}
	_, _ = fmt.Fprintf(r.console, "\nThe same difference with field names (message %d; recorded side read with %s, new side with %s):\n", d.MessageIndex+1, orUnnamed(d.Expected), orUnnamed(d.Actual))
	logDiffs := matcher.NewDiffsPrinterOut(r.console, testCase)
	logDiffs.PushBodyDiff(d.ExpectedJSON, d.ActualJSON, nil)
	if err := logDiffs.Render(); err != nil {
		r.logger.Debug("could not print the decoded gRPC diff", zap.String("testcase", testCase), zap.Error(err))
	}
}

func orUnnamed(label string) string {
	if strings.TrimSpace(label) == "" {
		return "its schema"
	}
	return label
}

// schemaWalk is what one walk of a method's response type finds.
type schemaWalk struct {
	// maps are the field-number paths of every map field (entries have no
	// order in protobuf), maps inside a map's value message included.
	maps []string
	// opaque are the field-name paths, as decoded JSON spells them (proto
	// names, no list indices), of every field a noise path may name whole but
	// not step past (fieldNumberPathOf refuses the step): a map, whose JSON
	// keys are entry keys, and the well-known types whose JSON is not their
	// fields.
	opaque []string
	// opaqueNums are the same fields by field-number path ("4", "2.3").
	opaqueNums []string
	// shapes are the fields a name path can reach, by field-number path:
	// what each is, for a learner of noise by field number.
	shapes map[string]models.GrpcFieldShape
	// visited counts the fields walked and well-known map paths generated (at
	// most maxWalkFields).
	visited int
	// mapSet is maps as the set the comparison reads, built once per walk.
	mapSet map[string]bool
	// packed are the repeated scalar fields, by field-number path, those
	// inside a map's value included (which shapes leaves out), as the set
	// the comparison reads (grpcMatcher.WithPackedFieldSet).
	packed map[string]models.GrpcFieldShape
	// complete says every field a name path can reach was visited. A
	// recursive type is followed maxTypeRepeats levels deep and the walk
	// stops after maxWalkFields fields, so a deeper map keeps its order (as
	// without a schema), and a deeper opaque field is not listed.
	complete bool
}

const (
	maxMapFieldDepth = 32
	// maxTypeRepeats is how many times one message type may recur on a
	// path: a tree's maps a few levels down are listed; deeper ones keep
	// their order, as without a schema.
	maxTypeRepeats = 8
	// maxWalkFields bounds the work of one walk: a schema whose recursive
	// types reach many fields at every level would otherwise be walked
	// exhaustively (k^maxTypeRepeats fields for k self-referencing fields).
	maxWalkFields = 20000
)

// walkSchema walks the fields reachable from md, bounded in depth, type
// repeats and fields visited. Every field a name path can reach is walked
// first; the messages inside map values, where only nested maps matter, after,
// so the budget running out there cannot hide them.
func walkSchema(md protoreflect.MessageDescriptor) schemaWalk {
	w := schemaWalk{complete: true, shapes: map[string]models.GrpcFieldShape{}, packed: map[string]models.GrpcFieldShape{}}
	seen := map[protoreflect.FullName]int{}
	type deferred struct {
		m      protoreflect.MessageDescriptor
		prefix string
		depth  int
	}
	var later []deferred
	// mapsOnly: inside a map's value, where only nested maps matter (a name
	// path cannot reach there).
	var walk func(m protoreflect.MessageDescriptor, numPrefix, namePrefix string, depth int, mapsOnly bool)
	walk = func(m protoreflect.MessageDescriptor, numPrefix, namePrefix string, depth int, mapsOnly bool) {
		if m == nil {
			return
		}
		if seen[m.FullName()] >= maxTypeRepeats || depth > maxMapFieldDepth {
			// Inside a map's value no name path reaches: a cut there only
			// leaves deeper maps in their order.
			if !mapsOnly {
				w.complete = false
			}
			return
		}
		seen[m.FullName()]++
		defer func() { seen[m.FullName()]-- }()
		fields := m.Fields()
		for i := 0; i < fields.Len(); i++ {
			if w.visited >= maxWalkFields {
				if !mapsOnly {
					w.complete = false
				}
				return
			}
			w.visited++
			fd := fields.Get(i)
			np, nm := strconv.Itoa(int(fd.Number())), fd.TextName()
			if numPrefix != "" {
				np = numPrefix + "." + np
			}
			if namePrefix != "" {
				nm = namePrefix + "." + nm
			}
			if !mapsOnly && !fd.IsMap() {
				w.shapes[np] = fieldShape(fd)
			}
			if !fd.IsMap() && fd.IsList() {
				// Inside a map's value too (mapsOnly), where no name
				// path reaches: its elements compare however packed
				// all the same.
				if shape := fieldShape(fd); shape.Kind == models.GrpcFieldScalar {
					w.packed[np] = shape
				}
			}
			switch {
			case fd.IsMap():
				w.maps = append(w.maps, np)
				if !mapsOnly {
					w.opaque = append(w.opaque, nm)
					w.opaqueNums = append(w.opaqueNums, np)
				}
				// A map's value may be a message holding maps of its own:
				// entries are field 1 (key) and 2 (value).
				if v := fd.MapValue(); v.Message() != nil {
					if mapsOnly {
						walk(v.Message(), np+".2", "", depth+1, true)
					} else {
						later = append(later, deferred{v.Message(), np + ".2", depth + 1})
					}
				}
			case fd.Message() != nil && protoschema.JSONIsNotItsFields(fd.Message().FullName()):
				if !mapsOnly {
					w.opaque = append(w.opaque, nm)
					w.opaqueNums = append(w.opaqueNums, np)
				}
				// Their own maps are fixed: not walked, as Struct recurses
				// through Value without end. Each path counts against the
				// budget, as a walked field does.
				paths := wellKnownMapPaths(fd.Message().FullName(), np)
				if w.visited+len(paths) > maxWalkFields {
					w.visited = maxWalkFields
					if !mapsOnly {
						w.complete = false
					}
					return
				}
				w.visited += len(paths)
				w.maps = append(w.maps, paths...)
			case fd.Message() != nil:
				walk(fd.Message(), np, nm, depth+1, mapsOnly)
			}
		}
	}
	walk(md, "", "", 0, false)
	for _, d := range later {
		walk(d.m, d.prefix, "", d.depth, true)
	}
	sort.Strings(w.maps)
	sort.Strings(w.opaque)
	sort.Strings(w.opaqueNums)
	w.mapSet = make(map[string]bool, len(w.maps))
	for _, p := range w.maps {
		w.mapSet[p] = true
	}
	return w
}

// fieldShape is what fd is, as a learner of noise by field number reads it
// (models.GrpcFieldShape). A field has implicit presence when it is a
// singular scalar, string or bytes with no presence of its own (proto3, not
// optional): absent from the wire exactly when it holds its default.
func fieldShape(fd protoreflect.FieldDescriptor) models.GrpcFieldShape {
	shape := models.GrpcFieldShape{Kind: models.GrpcFieldScalar}
	switch {
	case fd.Message() != nil:
		shape.Kind = models.GrpcFieldMessage
	case fd.Kind() == protoreflect.StringKind:
		shape.Kind = models.GrpcFieldString
	case fd.Kind() == protoreflect.BytesKind:
		shape.Kind = models.GrpcFieldBytes
	}
	shape.ImplicitPresence = fd.Message() == nil && !fd.IsList() && !fd.HasPresence()
	shape.Repeated = fd.IsList()
	shape.Bool = fd.Kind() == protoreflect.BoolKind
	switch fd.Kind() {
	case protoreflect.Int32Kind, protoreflect.Uint32Kind, protoreflect.Sint32Kind, protoreflect.EnumKind:
		shape.Varint32 = true
	}
	switch fd.Kind() {
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		shape.Width = 4
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		shape.Width = 8
	}
	return shape
}

// wellKnownMapPaths are the map fields of a well-known type whose JSON is not
// its fields, at prefix, nested up to maxWellKnownNesting objects and lists
// deep: a Struct's entries (fields, 1) and, inside each entry's Value (1.2), a
// nested object (struct_value 5) or list (list_value 6, whose values are 1);
// a Value's object or list; a ListValue's elements. The paths are fixed, so
// they are generated, not walked: a Struct recurses through Value without end.
func wellKnownMapPaths(name protoreflect.FullName, prefix string) []string {
	var out []string
	var structAt, valueAt, listAt func(p string, level int)
	structAt = func(p string, level int) {
		out = append(out, p+".1")
		valueAt(p+".1.2", level+1)
	}
	valueAt = func(p string, level int) {
		if level > maxWellKnownNesting {
			return
		}
		structAt(p+".5", level)
		listAt(p+".6", level)
	}
	listAt = func(p string, level int) {
		valueAt(p+".1", level+1)
	}
	switch name {
	case "google.protobuf.Struct":
		structAt(prefix, 0)
	case "google.protobuf.Value":
		valueAt(prefix, 0)
	case "google.protobuf.ListValue":
		listAt(prefix, 0)
	}
	return out
}

// maxWellKnownNesting is how many objects and lists deep inside a Struct,
// Value or ListValue its maps are listed (compared in any order). Deeper ones
// keep their order, as without a schema. The paths double per level.
const maxWellKnownNesting = 6

// mapFieldPaths lists, by field-number path, every map field reachable from
// md (walkSchema).
func mapFieldPaths(md protoreflect.MessageDescriptor) []string { return walkSchema(md).maps }

// opaqueFieldNames lists, by field-name path, every field reachable from md a
// noise path can name whole but not step past (walkSchema).
func opaqueFieldNames(md protoreflect.MessageDescriptor) []string { return walkSchema(md).opaque }

// walkKey names one walk: a schema and a method of it.
type walkKey struct {
	schema *protoschema.Schema
	method string
}

// walk is walkSchema of the method's response type, once per schema and
// method for the run: it runs for every gRPC comparison.
func (g *grpcSchemas) walk(s *protoschema.Schema, method string, md protoreflect.MessageDescriptor) schemaWalk {
	key := walkKey{schema: s, method: method}
	if w, ok := g.walks.Load(key); ok {
		return w.(schemaWalk)
	}
	w := walkSchema(md)
	g.walks.Store(key, w)
	return w
}

// showGrpcBodiesDecoded says, in Result.GrpcDecode, which schema reads each
// side of a gRPC test, passed or failed, and shows one message of each side
// with field names: the first that differs, else (a passed test, one that
// failed on its status, headers or message count, or one whose assertions
// replaced the comparison) the first (MessageIndex: which message of a
// stream). bodiesCompared is false when assertions replaced the comparison.
// The verdict and BodyResult -- the protoscope the comparison read, as it
// canonicalized it (fields sorted; a repeated scalar's elements one per
// line, however they were packed, when the recorded schema was read; with
// order ignored, a repeated field's elements sorted too), which reports and
// noise
// learners consume -- are not touched. Both sides are decoded or neither
// is: a recorded side with no schema leaves both as recorded, with the
// reason. The console's diff, printed by the comparison,
// shows the recorded form. The call's first message (reqMsgs, sent as
// recorded) is decoded with the recorded side's schema whenever that reads
// it, even where the response sides are not (showGrpcRecordedDecoded), and
// so are the names of the noise keys (noise) written by field number.
func (r *Replayer) showGrpcBodiesDecoded(res *models.Result, view *grpcProtoView, reqMsgs, expMsgs, actMsgs []models.GrpcLengthPrefixedMessage, noise map[string][]string, bodiesCompared bool) {
	if res == nil || view == nil {
		return
	}
	defer showGrpcRecordedDecoded(res, view, reqMsgs, noise)
	row := -1
	if bodiesCompared {
		idx := 0
		for i := range res.BodyResult {
			if res.BodyResult[i].Type != models.GrpcData {
				continue
			}
			if !res.BodyResult[i].Normal {
				row = idx
				break
			}
			idx++
		}
	}
	differs := row >= 0
	if !differs {
		if len(expMsgs) == 0 || len(actMsgs) == 0 {
			// No message on a side: no body to show.
			return
		}
		row = 0
	}
	info := &models.GrpcDecodeInfo{Note: view.note, MessageIndex: row}
	res.GrpcDecode = info
	// The recorded schema's field shapes, whenever the noise is read with
	// it, whether or not the bodies can be shown decoded: the comparison
	// read its repeated scalars by them (compareGRPCWithSchemas:
	// WithPackedFieldSet), and a learner of noise reads them so.
	if ns, md := view.noiseSchema(); ns != nil && ns == view.expected && md != nil {
		walked := r.grpcSchemas.walk(ns, view.method, md)
		// A copy: the walk is shared by every result of the run.
		info.OpaqueFields, info.OpaqueFieldsComplete = slices.Clone(walked.opaque), walked.complete
		info.OpaqueFieldNumbers = slices.Clone(walked.opaqueNums)
		info.FieldShapes = maps.Clone(walked.shapes)
	}
	if view.expected == nil || view.actual == nil {
		// Each side that has no schema says why: both reasons when neither
		// has one, as either upload alone decodes nothing.
		// The same reason once: a release under test that is the recorded
		// release says the same of both sides.
		if view.actual == nil && (info.Note == "" || view.actualNote != "" && view.actualNote != view.note) {
			info.Note = joinNotes(info.Note, newResponseNote(view.actualNote))
		}
		return
	}
	exp, expErr := decodeResponse(view.expected, view.method, expMsgs[row].DecodedData)
	act, actErr := decodeResponse(view.actual, view.method, actMsgs[row].DecodedData)
	if expErr != nil || actErr != nil {
		info.Note = "the bodies could not be decoded with their schemas, so they are shown as recorded: " + firstErr(expErr, actErr).Error()
		return
	}
	info.ExpectedJSON, info.ActualJSON = string(exp.JSON), string(act.JSON)
	info.Expected, info.Actual = view.expectedLabel, view.actualLabel
	info.ExpectedUnknownFields, info.ActualUnknownFields = exp.UnknownFields, act.UnknownFields
	if differs && sameJSON(exp.JSON, act.JSON) {
		info.Note = encodingOnlyNote
	}
	if !differs && len(expMsgs) != len(actMsgs) {
		info.Note = fmt.Sprintf("the streams carry a different number of messages (%d recorded, %d now); the first of each is shown", len(expMsgs), len(actMsgs))
	}
}

// newResponseNote says why the new side was read with no schema: the
// source's reason (the release being replayed has no upload, and the command
// that gives it one), else how to give it one.
func newResponseNote(reason string) string {
	if reason = strings.TrimSpace(reason); reason != "" {
		return GrpcNewResponseNote + reason
	}
	return GrpcNewResponseNote + "give the run its protos (--proto-dir) or upload them for the release being replayed"
}

// GrpcNewResponseNote starts the part of Result.GrpcDecode's note that says
// why the new response was not decoded. When the recorded side has no schema
// either, it follows that side's reason after "; ".
const GrpcNewResponseNote = "no schema for the new response: "

// showGrpcRecordedDecoded sets, with the recorded side's schema, what a
// report shows of the recorded call without decoding it again later (with
// whatever proto is uploaded then): Result.GrpcDecode's Request and
// RequestJSON, the call's first message, else RequestNote, why not; and
// FieldNumbers, the field names of the test's noise keys written by field
// number ("body.3" is body.status), read from the schema alone, so bounded by
// the noise, never by the messages. Nothing when that side has no schema;
// when it does not define the method, only RequestNote, which says so. Each
// part only when it reads.
func showGrpcRecordedDecoded(res *models.Result, view *grpcProtoView, reqMsgs []models.GrpcLengthPrefixedMessage, noise map[string][]string) {
	if view.expected == nil {
		return
	}
	reqMD, respMD, err := view.expected.MessageTypes(view.method)
	if err != nil {
		// The recorded release's schema does not define the method (an RPC
		// added after that upload): nothing to name, but the request says why.
		if len(reqMsgs) > 0 {
			attachGrpcRequestNote(res, view, cutGrpcNote("the recorded release's schema does not define "+view.method+": "+err.Error()))
		}
		return
	}
	// The request decoded, or why not (RequestNote): the schema is there, so
	// a report says so rather than leave a reader to guess. A message
	// recorded past grpcRequestRecordedBytes is not decoded at all: what it
	// costs each result is bounded, whatever its decode.
	var reqJSON, reqNote string
	if len(reqMsgs) > 0 {
		switch recorded := len(reqMsgs[0].DecodedData); {
		case recorded > grpcRequestRecordedBytes:
			reqNote = fmt.Sprintf("the request is recorded at %d bytes, past the %d a report decodes", recorded, grpcRequestRecordedBytes)
		default:
			dec, err := view.expected.DecodeProtoscope(reqMD, reqMsgs[0].DecodedData)
			switch {
			case err != nil:
				reqNote = cutGrpcNote("the request did not decode with its schema: " + err.Error())
			case len(dec.JSON) > grpcRequestJSONBytes:
				reqNote = fmt.Sprintf("the request decodes to %d bytes, past the %d a report keeps", len(dec.JSON), grpcRequestJSONBytes)
			default:
				reqJSON = string(dec.JSON)
			}
		}
	}
	// The body paths of the noise as the matcher reads them (SplitNoise,
	// canonical.go): "body.<path>" keys and a "body" key's listed paths, with
	// "body." and then "decoded_data." before a path ignored.
	var paths []string
	for key, values := range noise {
		key = strings.ToLower(key)
		if key == "body" {
			for _, v := range values {
				paths = append(paths, bodyNoisePath(strings.ToLower(v)))
			}
			continue
		}
		if p, ok := strings.CutPrefix(key, "body."); ok {
			paths = append(paths, bodyNoisePath(p))
		}
	}
	sort.Strings(paths)
	numbers := protoschema.FieldNamesOf(respMD, paths)
	if reqJSON == "" && reqNote == "" && numbers == nil {
		return
	}
	attachGrpcRequestNote(res, view, reqNote)
	if reqJSON != "" {
		res.GrpcDecode.Request, res.GrpcDecode.RequestJSON = view.expectedLabel, reqJSON
	}
	res.GrpcDecode.FieldNumbers = numbers
}

// attachGrpcRequestNote sets the request's note on the result's decode,
// creating it when the response sides left none: a response with no message
// has no body to show; the call still does.
func attachGrpcRequestNote(res *models.Result, view *grpcProtoView, note string) {
	if res.GrpcDecode == nil {
		res.GrpcDecode = &models.GrpcDecodeInfo{Note: view.note}
	}
	res.GrpcDecode.RequestNote = note
}

// cutGrpcNote bounds a note that carries a decoder's error, which can quote
// the message it read.
func cutGrpcNote(note string) string {
	const max = 300
	if len(note) <= max {
		return note
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(note[cut]) {
		cut--
	}
	return note[:cut] + "…"
}

// grpcRequestJSONBytes bounds the request message showGrpcRecordedDecoded
// stores decoded in every gRPC result: a larger one is shown as recorded, by
// field number, rather than adding its decode to each result.
const grpcRequestJSONBytes = 64 << 10

// grpcRequestRecordedBytes is the largest recorded (protoscope) request
// showGrpcRecordedDecoded decodes: a cap on what decoding costs each result
// (a 3 MB request costs about 400 MB of allocations). Protoscope can be many
// times its JSON (packed doubles: about 17 bytes a value against 2), so a
// request past it may have decoded within grpcRequestJSONBytes; it is shown
// as recorded.
const grpcRequestRecordedBytes = 4 * grpcRequestJSONBytes

// bodyNoisePath is a body noise path as the matcher reads it: "body." and then
// "decoded_data." before it ignored (canonical.go).
func bodyNoisePath(p string) string {
	return strings.TrimPrefix(strings.TrimPrefix(p, "body."), "decoded_data.")
}

func decodeResponse(s *protoschema.Schema, method, body string) (*protoschema.Decoded, error) {
	_, resp, err := s.MessageTypes(method)
	if err != nil {
		return nil, err
	}
	return s.DecodeProtoscope(resp, body)
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return bytes.Equal(a, b)
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

// fieldsNewSinceRecording reports whether every field a gRPC answer added
// (grpcMatcher.AddedFieldsOnly) is one the build added since tc was
// recorded: the proto uploaded for the release tc's set was recorded on (the
// schema source's, never the run's own protos or main's, which are of
// another build) does not define it at its place. proto3 writes no field at
// its zero value, so a field that proto defines was there, at zero, and the
// answer changed its value: not new. With no such proto (a plain keploy
// test, a release none was uploaded for) no field is known to be new.
func (r *Replayer) fieldsNewSinceRecording(tc *models.TestCase, testSetID string, added []grpcMatcher.AddedField) bool {
	if r.grpcSchemas.source == nil || len(added) == 0 {
		return false
	}
	rec := r.recordedSchemaFor(context.Background(), testSetID)
	if rec.schema == nil || !strings.HasPrefix(rec.label, "release:") {
		return false
	}
	_, md, err := rec.schema.MessageTypes(tc.GrpcReq.Headers.PseudoHeaders[":path"])
	if err != nil || md == nil {
		return false
	}
	for _, f := range added {
		if definesFieldPath(md, f.Path) {
			return false
		}
	}
	return true
}

// definesFieldPath reports whether md defines the field at path, its field
// numbers with each one's occurrence ("3#0.2#1"): every number on the way, a
// message each but the last. A path through a field md does not define is
// one it does not; one through a defined field that is no message (bytes a
// protoscope reading took for a message) is that field's value: defined.
func definesFieldPath(md protoreflect.MessageDescriptor, path string) bool {
	segs := strings.Split(path, ".")
	for i, seg := range segs {
		num, _, _ := strings.Cut(seg, "#")
		// A field number is at most 2^29-1: one past int32 is no field,
		// never one wrapped onto a defined number.
		n, err := strconv.ParseInt(num, 10, 32)
		if err != nil || md == nil {
			return false
		}
		fd := md.Fields().ByNumber(protoreflect.FieldNumber(n))
		if fd == nil {
			return false
		}
		if i < len(segs)-1 {
			if fd.Message() == nil {
				// A defined field that holds no message (bytes, a string, a
				// packed list) that protoscope happened to read as one: what
				// is "under" it is its value, so the field is there, defined.
				return true
			}
			// A map field's message is its entry (key 1, value 2), as
			// protoscope writes each entry.
			md = fd.Message()
		}
	}
	return true
}
