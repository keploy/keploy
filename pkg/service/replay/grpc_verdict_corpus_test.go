package replay

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// The gRPC verdict corpus: recorded responses (testdata/grpc_verdicts/
// corpus.yaml) each replayed against itself, against the response a replay
// got, and against edits of it, each the change one grading or noise rule
// is about; every case read with no schema and with its app's protos. Each
// case's verdict (pass or fail, risk, category, the fields that changed,
// the noise an auto-replay learns from it, and whether the case passes with
// that noise) is checked against what the rule the case exercises says,
// and against the verdict the matcher gave before gRPC bodies were graded
// and learned by field number (verdicts_main.json: this test, run with
// KEPLOY_GRPC_VERDICTS_OUT=<file> in a checkout of that matcher, 8b68b8165,
// with testdata/grpc_verdicts/main_learner.go.txt as
// grpc_verdict_learner_test.go, the learner auto-replay ran then). Every verdict that
// changed must be one its rule explains; with a schema none may change but
// where a rule allows it (schemaChange).

type grpcVerdictCorpus struct {
	Cases []struct {
		Name     string `yaml:"name"`
		App      string `yaml:"app"`
		Path     string `yaml:"path"`
		Recorded string `yaml:"recorded"`
		Live     string `yaml:"live"`
		// SchemaChange names the change of this recording's verdicts read
		// with a schema that its own reading explains, when no variant's
		// rule does (grpcRecordingChanges).
		SchemaChange string `yaml:"schemaChange"`
		// FieldNames are names its schema gives fields of the recorded
		// body, by path, for the variants that key noise by field name.
		FieldNames map[string]string `yaml:"fieldNames"`
	} `yaml:"cases"`
}

// grpcVerdict is one case's verdict. Learned holds the noise keys as an
// auto-replay stores them: by field name (decoded) before, by field number
// now, so with a schema only whether noise was learned and whether the case
// then passes are compared.
type grpcVerdict struct {
	ID             string   `json:"id"`
	Status         string   `json:"status"`
	Risk           string   `json:"risk,omitempty"`
	Category       []string `json:"category,omitempty"`
	Added          []string `json:"added,omitempty"`
	Removed        []string `json:"removed,omitempty"`
	TypeChanges    []string `json:"typeChanges,omitempty"`
	ValueChanges   []string `json:"valueChanges,omitempty"`
	Learned        []string `json:"learned,omitempty"`
	Refused        string   `json:"refused,omitempty"`
	PassAfterLearn bool     `json:"passAfterLearn,omitempty"`
}

// grpcVariant is one edit of a recorded response and the rule it exercises:
// expect is what that rule says of the verdict (schema: read with the app's
// protos). schemaChange, when set, is the one change of a verdict read with
// a schema that the rule makes (before, now), and schemaWhy says why.
type grpcVariant struct {
	name         string
	rule         string
	live         string
	noise        map[string][]string
	keepOrder    bool
	expect       func(v grpcVerdict, schema bool) bool
	schemaChange func(before, now grpcVerdict) bool
	schemaWhy    string
}

// grpcRecordingChanges are the changes, read with a schema, that one
// recording's own reading explains (corpus.yaml's schemaChange names one).
var grpcRecordingChanges = map[string]struct {
	why   string
	match func(before, now grpcVerdict) bool
}{
	"undecodable-before": {
		why: "before, canonicalization left a closing brace after a protoscope comment (a float's \"# 0x...i64\"), which took the brace in, so the schema could not decode the body and every change to it was graded HIGH SCHEMA_BROKEN naming no field; the brace now goes on its own line and the body is decoded",
		match: func(before, now grpcVerdict) bool {
			return before.Status == "failed" && before.Risk == "HIGH" && slices.Equal(before.Category, []string{"SCHEMA_BROKEN"}) &&
				len(before.Added)+len(before.Removed)+len(before.TypeChanges)+len(before.ValueChanges) == 0 &&
				now.Status == "failed"
		},
	},
}

func failedAs(v grpcVerdict, risk string, cats ...string) bool {
	return v.Status == "failed" && v.Risk == risk && (cats == nil || slices.Equal(v.Category, cats))
}

func learnedAndPasses(v grpcVerdict) bool {
	return len(v.Learned) > 0 && v.Refused == "" && v.PassAfterLearn
}

// learnedExactly reports whether v learned exactly the keys want, and then
// passes.
func learnedExactly(v grpcVerdict, want []string) bool {
	got := slices.Sorted(slices.Values(v.Learned))
	return learnedAndPasses(v) && slices.Equal(got, slices.Sorted(slices.Values(want)))
}

// driftedKeys are the noise keys ("body.5.9") of the fields whose values
// differ between two protoscope bodies of the same fields: a one-line field
// of another value, or a string one side's protoscope read as fields (a
// fresh id's bytes often parse), named at the path that is one line on the
// other side.
func driftedKeys(recorded, live string) []string {
	leaves := func(body string) map[string]string {
		out := map[string]string{}
		for _, l := range protoscopeLeaves(body) {
			out[l.path] = l.value
		}
		return out
	}
	rec, act := leaves(recorded), leaves(live)
	key := func(path string) string {
		parts := strings.Split(path, ".")
		for i := 1; i <= len(parts); i++ {
			p := strings.Join(parts[:i], ".")
			if _, ok := rec[p]; ok {
				return "body." + p
			}
			if _, ok := act[p]; ok {
				return "body." + p
			}
		}
		return "body." + path
	}
	var out []string
	for _, side := range []map[string]string{rec, act} {
		for p, v := range side {
			if rec[p] == act[p] && v == rec[p] {
				continue
			}
			if k := key(p); !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	return out
}

func notLearned(v grpcVerdict) bool { return len(v.Learned) == 0 || v.Refused != "" }

// protoscopeLeaf is a one-line field of a protoscope message: its line, its
// field-number noise path ("5.9") and its value.
type protoscopeLeaf struct {
	line  int
	path  string
	value string
}

var leafLine = regexp.MustCompile(`^(\s*)(\d+): (.*)$`)

// protoscopeLeaves are the one-line fields of body, by line.
func protoscopeLeaves(body string) []protoscopeLeaf {
	var out []protoscopeLeaf
	var stack []string
	for i, l := range strings.Split(body, "\n") {
		t := strings.TrimSpace(l)
		if t == "}" {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		m := leafLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		path := strings.Join(append(slices.Clone(stack), m[2]), ".")
		if m[3] == "{" || m[3] == "!{" {
			stack = append(stack, m[2])
			continue
		}
		out = append(out, protoscopeLeaf{line: i, path: path, value: m[3]})
	}
	return out
}

// drift changes every letter and digit of s to the next one, keeping its
// length.
func drift(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'a' && c < 'z', c >= 'A' && c < 'Z':
			b[i] = c + 1
		case c == 'z':
			b[i] = 'a'
		case c == 'Z':
			b[i] = 'A'
		case c >= '1' && c < '9':
			b[i] = c + 1
		case c == '9':
			b[i] = '1'
		}
	}
	return string(b)
}

func setLine(body string, line int, text string) string {
	ls := strings.Split(body, "\n")
	ls[line] = text
	return strings.Join(ls, "\n")
}

// topBlocks splits body into its top-level field blocks (a field's line,
// with its message's lines).
func topBlocks(body string) []string {
	var out []string
	depth := 0
	for _, l := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		if depth == 0 {
			out = append(out, l)
		} else {
			out[len(out)-1] += "\n" + l
		}
		depth += strings.Count(l, "{") - strings.Count(l, "}")
	}
	return out
}

func blockNumber(b string) string {
	n, _, _ := strings.Cut(b, ":")
	return strings.TrimSpace(n)
}

// grpcVariants are the cases derived from one recorded response.
func grpcVariants(recorded, live string, names map[string]string) []grpcVariant {
	vs := []grpcVariant{{
		name: "same", rule: "an unchanged response passes", live: recorded,
		expect: func(v grpcVerdict, _ bool) bool { return v.Status == "passed" },
	}}
	// Rule 1: a value that drifted under an unchanged schema is a MEDIUM
	// value change, learned as exactly the field numbers that drifted and
	// then passing, unless the path also names an occurrence that did not
	// drift (a repeated field: OVER_BROAD) or lies in a list of messages
	// compared ignoring order (which element drifted is unknowable:
	// ORDER_AMBIGUOUS).
	leaves := protoscopeLeaves(recorded)
	occurrences := map[string]int{}
	for _, l := range leaves {
		occurrences[l.path]++
	}
	topCounts := map[string]int{}
	for _, b := range topBlocks(recorded) {
		topCounts[blockNumber(b)]++
	}
	// refusalAllowed reports whether a learner may refuse the drifts at
	// want for the reasons refused gives ("REASON path ..." each): every
	// path refused must be one of want, and for a reason allowed there:
	// OVER_BROAD only for a path the recorded body holds more than once,
	// ORDER_AMBIGUOUS only for one under a repeated top-level field
	// compared ignoring order.
	refusalAllowed := func(want []string, refused string, keepOrder bool) bool {
		skips := refusedPaths(refused)
		if len(skips) == 0 {
			return false
		}
		for _, sk := range skips {
			if !slices.Contains(want, "body."+sk.path) {
				return false
			}
			top, _, _ := strings.Cut(sk.path, ".")
			switch sk.reason {
			case "OVER_BROAD":
				if occurrences[sk.path] <= 1 {
					return false
				}
			case "ORDER_AMBIGUOUS":
				if topCounts[top] <= 1 || keepOrder {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	valueChange := func(want []string, keepOrder bool) func(v grpcVerdict, _ bool) bool {
		return func(v grpcVerdict, _ bool) bool {
			if !failedAs(v, "MEDIUM", "SCHEMA_UNCHANGED") {
				return false
			}
			if learnedExactly(v, want) {
				return true
			}
			return len(v.Learned) == 0 && refusalAllowed(want, v.Refused, keepOrder)
		}
	}
	if live != "" {
		vs = append(vs, grpcVariant{name: "live", rule: "rule 1: a value that drifted is a value change, learned by field number", live: live, expect: valueChange(driftedKeys(recorded, live), false)})
	}
	var str, num *protoscopeLeaf
	for i := range leaves {
		l := &leaves[i]
		if str == nil && strings.HasPrefix(l.value, `{"`) && strings.HasSuffix(l.value, `"}`) && len(l.value) > 4 {
			str = l
		}
		if num == nil && regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(l.value) {
			num = l
		}
	}
	lineOf := func(l *protoscopeLeaf, value string) string {
		orig := strings.Split(recorded, "\n")[l.line]
		return orig[:strings.Index(orig, ": ")+2] + value
	}
	if str != nil {
		drifted := setLine(recorded, str.line, lineOf(str, `{"`+drift(str.value[2:len(str.value)-2])+`"}`))
		inner := str.value[2 : len(str.value)-2]
		vs = append(vs,
			grpcVariant{name: "string-drift", rule: "rule 1 / rule B: a string's value change is a value change", live: drifted, expect: valueChange([]string{"body." + str.path}, false)},
			grpcVariant{name: "string-drift+number-noise", rule: "body noise by field number is honoured with and without a schema", live: drifted,
				noise:  map[string][]string{"body." + str.path: {}},
				expect: func(v grpcVerdict, _ bool) bool { return v.Status == "passed" }},
			grpcVariant{name: "string-drift+pattern-both", rule: "a value its noise pattern allows passes", live: drifted,
				noise:  map[string][]string{"body." + str.path: {".*"}},
				expect: func(v grpcVerdict, _ bool) bool { return v.Status == "passed" }},
			grpcVariant{name: "string-drift+pattern-recorded", rule: "a value outside its noise pattern is a changed value", live: drifted,
				noise: map[string][]string{"body." + str.path: {"^" + regexp.QuoteMeta(inner) + "$"}},
				schemaChange: func(before, now grpcVerdict) bool {
					return failedAs(before, "LOW", "SCHEMA_ADDED") && failedAs(now, "MEDIUM", "SCHEMA_UNCHANGED")
				},
				schemaWhy: "the field its pattern allowed is kept as a mark, not dropped: before, read with the schema, the recorded side lacked it and the change read as a field added (LOW SCHEMA_ADDED)",
				// The learner itself leaves the field to the pattern its
				// author wrote, not only the caller (withExistingNoise),
				// unless it refuses the drift for its place first.
				expect: func(v grpcVerdict, _ bool) bool {
					return failedAs(v, "MEDIUM", "SCHEMA_UNCHANGED") && len(v.Learned) == 0 &&
						(strings.Contains(v.Refused, "PATTERN_TOO_NARROW "+str.path+" (held by body."+str.path+";") ||
							refusalAllowed([]string{"body." + str.path}, v.Refused, false))
				}},
		)
		if name := names[str.path]; name != "" {
			vs = append(vs, grpcVariant{name: "string-drift+name-pattern", rule: "a noise pattern keyed by field name holds its field: read with a schema, as the field's pattern; with none, it cannot be placed, so nothing is learned",
				live:  drifted,
				noise: map[string][]string{"body." + name: {"^x$"}},
				expect: func(v grpcVerdict, schema bool) bool {
					if !failedAs(v, "MEDIUM", "SCHEMA_UNCHANGED") || len(v.Learned) > 0 {
						return false
					}
					if schema {
						return strings.Contains(v.Refused, "PATTERN_TOO_NARROW "+str.path+" (held by body."+name+";")
					}
					return strings.Contains(v.Refused, "by field name to value patterns (body."+name+")")
				}})
		}
	}
	if num != nil {
		v := num.value
		last := v[len(v)-1]
		if last == '9' {
			last = '1'
		} else {
			last++
		}
		vs = append(vs,
			grpcVariant{name: "varint-drift", rule: "rule 1: a varint's value change is a value change (with a schema, a bool's other true value is none)",
				live: setLine(recorded, num.line, lineOf(num, v[:len(v)-1]+string(last))),
				expect: func(v grpcVerdict, schema bool) bool {
					return valueChange([]string{"body." + num.path}, false)(v, schema) ||
						// Only a bool reads 1 and 2 the same.
						schema && num.value == "1" && failedAs(v, "MEDIUM", "SCHEMA_UNCHANGED") && len(v.Learned) == 0 && strings.Contains(v.Refused, "read the same with their schemas")
				}},
			grpcVariant{name: "wire-changed", rule: "rule 2d: a field of another wire type is a changed schema",
				live: setLine(recorded, num.line, lineOf(num, `{"x"}`)),
				expect: func(v grpcVerdict, schema bool) bool {
					return failedAs(v, "HIGH", "SCHEMA_BROKEN") && notLearned(v)
				}},
		)
	}
	blocks := topBlocks(recorded)
	if len(blocks) > 1 && topCounts[blockNumber(blocks[len(blocks)-1])] == 1 {
		removed := strings.Join(blocks[:len(blocks)-1], "\n")
		gone := blockNumber(blocks[len(blocks)-1])
		vs = append(vs,
			grpcVariant{name: "field-removed", rule: "rule 2a: a field on one side only is a changed schema",
				live: removed,
				expect: func(v grpcVerdict, schema bool) bool {
					return failedAs(v, "HIGH", "SCHEMA_BROKEN") && notLearned(v)
				}},
			grpcVariant{name: "field-removed+pattern", rule: "a field its noise pattern allows, removed, still fails (it used to pass)",
				live: removed, noise: map[string][]string{"body." + gone: {".*"}},
				schemaChange: func(before, now grpcVerdict) bool { return before.Status == "passed" && now.Status == "failed" },
				schemaWhy:    "the field its pattern allowed is kept as a mark, so its removal is seen: before it passed",
				expect:       func(v grpcVerdict, _ bool) bool { return v.Status == "failed" && notLearned(v) }},
		)
	}
	vs = append(vs, grpcVariant{name: "field-added", rule: "rule 2a: a field added is a schema addition, never learned",
		live: strings.TrimRight(recorded, "\n") + "\n99: 7",
		expect: func(v grpcVerdict, schema bool) bool {
			return notLearned(v) && failedAs(v, "LOW", "SCHEMA_ADDED")
		}})
	counts := map[string]int{}
	for _, b := range blocks {
		counts[blockNumber(b)]++
	}
	for i, b := range blocks {
		n := blockNumber(b)
		if counts[n] < 2 {
			continue
		}
		longer := slices.Insert(slices.Clone(blocks), i, b)
		j := slices.IndexFunc(blocks[i+1:], func(x string) bool { return blockNumber(x) == n }) + i + 1
		swapped := slices.Clone(blocks)
		swapped[i], swapped[j] = swapped[j], swapped[i]
		vs = append(vs,
			grpcVariant{name: "list-shorter", rule: "rule A: a list one element shorter is a value change, never learned",
				live: strings.Join(slices.Delete(slices.Clone(blocks), i, i+1), "\n"),
				expect: func(v grpcVerdict, _ bool) bool {
					return failedAs(v, "MEDIUM", "SCHEMA_UNCHANGED") && notLearned(v)
				}},
			grpcVariant{name: "list-longer", rule: "rule A: a list of another length is a value change, never learned",
				live: strings.Join(longer, "\n"),
				expect: func(v grpcVerdict, schema bool) bool {
					return failedAs(v, "MEDIUM", "SCHEMA_UNCHANGED") && notLearned(v)
				}},
			grpcVariant{name: "list-reordered", rule: "a list in another order passes when ordering is ignored (the default), read with the recorded schema or not (keploy/enterprise#4091: the user's ordering contract holds with protos as without)",
				live:   strings.Join(swapped, "\n"),
				expect: func(v grpcVerdict, _ bool) bool { return v.Status == "passed" }},
			grpcVariant{name: "list-reordered-order-kept", rule: "a list in another order, ordering kept, fails and is never learned",
				live: strings.Join(swapped, "\n"), keepOrder: true,
				schemaChange: func(before, now grpcVerdict) bool {
					before.Learned, before.PassAfterLearn, before.Refused, now.Refused = nil, false, "", ""
					return len(now.Learned) == 0 && sameGrpcVerdict(before, now, true)
				},
				schemaWhy: "an order is no drifting value: before, read with the schema, a reordered list was learned whole by name",
				expect:    func(v grpcVerdict, _ bool) bool { return v.Status == "failed" && notLearned(v) }},
		)
		break
	}
	// A string in one element of a list, drifted with ordering kept
	// (keepOrder). In a list of messages its path names every
	// element's field, the others unchanged, so it is never learned
	// (OVER_BROAD). In a list of strings (the field itself repeats) the
	// path names the list, whose elements pair by nothing but their values:
	// it is learned, as a JSON array of scalars is.
	for _, l := range leaves {
		top, _, _ := strings.Cut(l.path, ".")
		if occurrences[l.path] < 2 || topCounts[top] < 2 || !strings.HasPrefix(l.value, `{"`) || !strings.HasSuffix(l.value, `"}`) || len(l.value) <= 4 {
			continue
		}
		orig := strings.Split(recorded, "\n")[l.line]
		line := orig[:strings.Index(orig, ": ")+2] + `{"` + drift(l.value[2:len(l.value)-2]) + `"}`
		// A list of strings: the field itself repeats, every occurrence a
		// leaf (not a list holding a message too, read as a list of
		// messages).
		if l.path == top && occurrences[top] == topCounts[top] {
			path := "body." + l.path
			vs = append(vs, grpcVariant{name: "repeated-drift-order-kept", rule: "rule 1: a value drifted in one element of a list of strings, ordering kept, is a value change learned on the list's path, as a JSON array of scalars is",
				live: setLine(recorded, l.line, line), keepOrder: true,
				expect: func(v grpcVerdict, _ bool) bool {
					return failedAs(v, "MEDIUM", "SCHEMA_UNCHANGED") && slices.Equal(v.Learned, []string{path}) && v.PassAfterLearn
				}})
			break
		}
		vs = append(vs, grpcVariant{name: "repeated-drift-order-kept", rule: "rule 1: a value drifted in one element of a list of messages, ordering kept, is a value change its path cannot be learned for (OVER_BROAD)",
			live: setLine(recorded, l.line, line), keepOrder: true,
			schemaChange: func(before, now grpcVerdict) bool {
				before.Learned, before.PassAfterLearn, before.Refused, now.Refused = nil, false, "", ""
				return len(now.Learned) == 0 && sameGrpcVerdict(before, now, true)
			},
			schemaWhy: "one element's drift is no drift of the list: before, read with the schema, a list with one element's field drifted was learned whole by name, silencing every element",
			expect: func(v grpcVerdict, _ bool) bool {
				return failedAs(v, "MEDIUM", "SCHEMA_UNCHANGED") && len(v.Learned) == 0 && strings.Contains(v.Refused, "OVER_BROAD")
			}})
		break
	}
	return vs
}

func grpcVerdictCase(path, body string, noise map[string][]string) *models.TestCase {
	return &models.TestCase{
		Name: "verdict-case",
		Kind: models.GRPC_EXPORT,
		GrpcReq: models.GrpcReq{Headers: models.GrpcHeaders{
			PseudoHeaders: map[string]string{":path": path},
		}},
		GrpcResp: models.GrpcResp{
			Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":status": "200"},
				OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
			},
			// The same length on both sides: the corpus is about bodies, and
			// a length that differs fails a test on its own.
			Body:     models.GrpcLengthPrefixedMessage{MessageLength: 64, DecodedData: body},
			Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
		},
		Noise: noise,
	}
}

func verdictOf(id string, pass bool, res *models.Result) grpcVerdict {
	v := grpcVerdict{ID: id, Status: "passed"}
	if pass {
		return v
	}
	v.Status = "failed"
	fi := res.FailureInfo
	v.Risk = string(fi.Risk)
	for _, c := range fi.Category {
		v.Category = append(v.Category, string(c))
	}
	sort.Strings(v.Category)
	if a := fi.Assessment; a != nil {
		v.Added, v.Removed, v.TypeChanges, v.ValueChanges = a.AddedFields, a.RemovedFields, a.TypeChanges, a.ValueChanges
	}
	return v
}

// runGrpcVerdictCorpus is every case's verdict, by ID
// ("<recording>/<variant>/<schema|no-schema>").
func runGrpcVerdictCorpus(t *testing.T) ([]grpcVerdict, map[string]grpcVariant, map[string]string) {
	t.Helper()
	dir := filepath.Join("testdata", "grpc_verdicts")
	raw, err := os.ReadFile(filepath.Join(dir, "corpus.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus grpcVerdictCorpus
	if err := yaml.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	var out []grpcVerdict
	variants := map[string]grpcVariant{}
	recordingChange := map[string]string{}
	for _, c := range corpus.Cases {
		for _, schema := range []bool{false, true} {
			for _, vr := range grpcVariants(c.Recorded, c.Live, c.FieldNames) {
				cfg := &config.Config{}
				cfg.Test.IgnoreOrdering = !vr.keepOrder
				mode := "no-schema"
				if schema {
					mode = "schema"
					abs, err := filepath.Abs(filepath.Join(dir, "protos", c.App))
					if err != nil {
						t.Fatal(err)
					}
					cfg.Test.ProtoDir = abs
				}
				r := &Replayer{config: cfg, logger: zap.NewNop()}
				id := c.Name + "/" + vr.name + "/" + mode
				tc := grpcVerdictCase(c.Path, c.Recorded, vr.noise)
				act := grpcVerdictCase(c.Path, vr.live, nil).GrpcResp
				pass, res := r.compareGRPCWithSchemas(tc, &act, "set-1", false, false, false)
				v := verdictOf(id, pass, res)
				if !pass && !models.IsAutoReplayHighRisk(res.FailureInfo) {
					// What an auto-replay learns: only from a failure it
					// does not take for a schema change, in the ordering it
					// compared with.
					keys, refused := learnGrpcNoise(*res, tc, cfg.Test.IgnoreOrdering)
					keys, refused = withExistingNoise(keys, refused, tc.Noise)
					v.Learned, v.Refused = keys, refused
					if len(keys) > 0 && refused == "" {
						learned := grpcVerdictCase(c.Path, c.Recorded, map[string][]string{})
						for k, p := range vr.noise {
							learned.Noise[k] = p
						}
						for _, k := range keys {
							learned.Noise[k] = []string{}
						}
						v.PassAfterLearn, _ = r.compareGRPCWithSchemas(learned, &act, "set-1", false, false, false)
					}
				}
				out = append(out, v)
				variants[id] = vr
				recordingChange[id] = c.SchemaChange
			}
		}
	}
	return out, variants, recordingChange
}

// refusedPath is one field a learner refused, and why.
type refusedPath struct{ reason, path string }

var refusedPathRe = regexp.MustCompile(`^([A-Z][A-Z_]+) ([0-9][0-9.]*)(?: \(held by [^;]+; replayed "(?:[^"\\]|\\.)*"\))?(?:, |$)`)

// refusedPaths are the fields refused names, as learnGrpcNoise renders
// them ("REASON path ...", joined by ", "), or nil unless every part of it
// reads as one: a skip of another form (no path, say) is not taken for an
// allowed one.
func refusedPaths(refused string) []refusedPath {
	var out []refusedPath
	for rest := refused; rest != ""; {
		m := refusedPathRe.FindStringSubmatch(rest)
		if m == nil {
			return nil
		}
		out = append(out, refusedPath{reason: m[1], path: m[2]})
		rest = rest[len(m[0]):]
	}
	return out
}

// withExistingNoise is what the auto-replay caller (k8s-proxy's
// fieldNumberNoiseCoverage) does with learned keys the case's noise already
// names, as "body.<path>" or "body.decoded_data.<path>": an entry with no
// patterns already ignores the field (the key is not learned again); one
// with patterns did not allow the value, so the case learns nothing and the
// user's pattern stays as written.
func withExistingNoise(keys []string, refused string, noise map[string][]string) ([]string, string) {
	if refused != "" {
		return nil, refused
	}
	var out []string
	for _, k := range keys {
		path := strings.TrimPrefix(k, "body.")
		held := false
		for _, key := range []string{"body." + path, "body.decoded_data." + path} {
			patterns, ok := noise[key]
			if !ok {
				continue
			}
			held = true
			if slices.ContainsFunc(patterns, func(p string) bool { return p != "" }) {
				return nil, "the noise entry " + key + " has patterns that do not allow the value"
			}
			break
		}
		if !held {
			out = append(out, k)
		}
	}
	return out, ""
}

// grpcVerdictsBefore are the corpus's verdicts before this change
// (verdicts_main.json), by ID.
func grpcVerdictsBefore(t *testing.T) map[string]grpcVerdict {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "grpc_verdicts", "verdicts_main.json"))
	if err != nil {
		t.Fatal(err)
	}
	var before []grpcVerdict
	if err := json.Unmarshal(raw, &before); err != nil {
		t.Fatal(err)
	}
	byID := map[string]grpcVerdict{}
	for _, v := range before {
		byID[v.ID] = v
	}
	return byID
}

// Every case's verdict is what the rule it exercises says, and every
// verdict that changed is listed with that rule.
func TestGrpcVerdictCorpus(t *testing.T) {
	verdicts, variants, recordingChange := runGrpcVerdictCorpus(t)
	if out := os.Getenv("KEPLOY_GRPC_VERDICTS_OUT"); out != "" {
		b, err := json.MarshalIndent(verdicts, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	before := grpcVerdictsBefore(t)
	checkSameCases(t, verdicts, before)
	var changed []string
	schemaChanged := 0
	for _, v := range verdicts {
		vr := variants[v.ID]
		schema := strings.HasSuffix(v.ID, "/schema")
		if !vr.expect(v, schema) {
			t.Errorf("%s: %s; verdict %+v", v.ID, vr.rule, v)
		}
		old, ok := before[v.ID]
		if !ok || sameGrpcVerdict(old, v, schema) {
			continue
		}
		why := vr.rule
		if schema {
			schemaChanged++
			why = schemaChangeWhy(vr, recordingChange[v.ID], old, v)
		}
		changed = append(changed, fmt.Sprintf("%s\n    before: %s\n    now:    %s\n    why:    %s", v.ID, verdictLine(old), verdictLine(v), why))
	}
	summary := fmt.Sprintf("%d cases, %d verdicts changed (%d read with a schema)", len(verdicts), len(changed), schemaChanged)
	t.Logf("%s:\n%s", summary, strings.Join(changed, "\n"))
	if out := os.Getenv("KEPLOY_GRPC_VERDICTS_DIFF"); out != "" {
		_ = os.WriteFile(out, []byte(summary+"\n\n"+strings.Join(changed, "\n")+"\n"), 0o644)
	}
}

// checkSameCases fails t unless verdicts and before are of the same cases:
// a case dropped from the corpus, or one main never graded, is no
// comparison.
func checkSameCases(t *testing.T, verdicts []grpcVerdict, before map[string]grpcVerdict) {
	t.Helper()
	seen := map[string]bool{}
	for _, v := range verdicts {
		seen[v.ID] = true
		if _, ok := before[v.ID]; !ok {
			t.Errorf("%s: no verdict before (regenerate verdicts_main.json)", v.ID)
		}
	}
	for id := range before {
		if !seen[id] {
			t.Errorf("%s: graded before, no longer in the corpus", id)
		}
	}
}

// schemaChangeWhy is the rule that explains a verdict read with a schema
// changing from before to now: the variant's when the change is the one it
// makes, else the recording's when it is the one its reading makes, else ""
// (unexplained).
func schemaChangeWhy(vr grpcVariant, recording string, before, now grpcVerdict) string {
	if vr.schemaChange != nil && vr.schemaChange(before, now) {
		return vr.schemaWhy
	}
	if rc, ok := grpcRecordingChanges[recording]; ok && rc.match(before, now) {
		return rc.why
	}
	return ""
}

// Read with a schema, a case's verdict is the one it had before (the noise
// learned compared by what it does, not how it is stored), except where a
// rule makes the very change seen: a field a noise pattern allows is kept as
// a mark, a reordered list is never learned, or a body the schema could not
// decode before (each named in its variant or its recording).
func TestGrpcVerdictCorpusWithASchemaIsUnchanged(t *testing.T) {
	if os.Getenv("KEPLOY_GRPC_VERDICTS_OUT") != "" {
		t.Skip("writing the corpus's verdicts")
	}
	verdicts, variants, recordingChange := runGrpcVerdictCorpus(t)
	before := grpcVerdictsBefore(t)
	checkSameCases(t, verdicts, before)
	n := 0
	for _, v := range verdicts {
		if !strings.HasSuffix(v.ID, "/schema") {
			continue
		}
		n++
		old, ok := before[v.ID]
		if !ok || sameGrpcVerdict(old, v, true) {
			continue
		}
		if schemaChangeWhy(variants[v.ID], recordingChange[v.ID], old, v) == "" {
			t.Errorf("%s: read with a schema, the verdict changed and no rule makes that change\n    before: %s\n    now:    %s", v.ID, verdictLine(old), verdictLine(v))
		}
	}
	if n == 0 {
		t.Fatal("no case was read with a schema")
	}
}

// sameGrpcVerdict compares two verdicts of a case; read with a schema, the
// noise learned is compared by how many paths it holds and whether the case
// then passes, as before it was stored by field name and now by field
// number, and why none was learned is not compared (the reasons name the
// fields by name before, by number now).
func sameGrpcVerdict(a, b grpcVerdict, schema bool) bool {
	if schema {
		a.Learned, b.Learned = learnedCount(a.Learned), learnedCount(b.Learned)
		a.Refused, b.Refused = "", ""
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func learnedCount(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	return []string{strconv.Itoa(len(keys)) + " paths"}
}

func verdictLine(v grpcVerdict) string {
	s := v.Status
	if v.Status == "failed" {
		s += " " + v.Risk + " " + strings.Join(v.Category, ",")
		for _, f := range []struct {
			name string
			l    []string
		}{{"added", v.Added}, {"removed", v.Removed}, {"type", v.TypeChanges}, {"value", v.ValueChanges}} {
			if len(f.l) > 0 {
				s += " " + f.name + "=" + strings.Join(f.l, ",")
			}
		}
	}
	if len(v.Learned) > 0 {
		s += fmt.Sprintf("; learned %v, passes after: %v", v.Learned, v.PassAfterLearn)
	}
	if v.Refused != "" {
		s += "; not learned: " + v.Refused
	}
	return s
}
