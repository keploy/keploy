package fastpathtest

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

// DefaultSizes is the recording-set size ladder exercised by Compare.
// 64 and 65 bracket the common 64-item chunk boundary; 5,000 exercises
// indexed multi-chunk paths.
var DefaultSizes = []int{1, 2, 64, 65, 300, 5000}

// DefaultTotalCalls is the total number of live calls executed by Compare
// across all scenarios.
const DefaultTotalCalls = 20000

// DefaultSeed is the deterministic PRNG seed used when Options.Seed is zero.
const DefaultSeed int64 = 20261227

// RecordSpec describes one generated recording for a parser adapter to build.
type RecordSpec struct {
	Name   string
	Used   bool
	Group  int
	Owner  Phase
	TestID string
	Fields []KV
}

// Clone returns a deep copy of r.
func (r RecordSpec) Clone() RecordSpec {
	cp := r
	cp.Fields = cloneKVs(r.Fields)
	return cp
}

// CallSpec describes one generated live call for a parser adapter to build.
type CallSpec struct {
	Phase  Phase
	TestID string
	Group  int
	Kind   string
	Fields []KV
}

// Clone returns a deep copy of c.
func (c CallSpec) Clone() CallSpec {
	cp := c
	cp.Fields = cloneKVs(c.Fields)
	return cp
}

// Generator converts protocol-agnostic recording and call specs into a
// parser's concrete types R and C. Implementations must be deterministic so
// counterexample shrinking reproduces failures identically.
type Generator[R, C any] interface {
	BuildRecord(spec RecordSpec) R
	BuildCall(spec CallSpec) C
}

// GeneratorFunc adapts two plain functions into a Generator[R, C].
type GeneratorFunc[R, C any] struct {
	Record func(spec RecordSpec) R
	Call   func(spec CallSpec) C
}

// BuildRecord calls Record.
func (g GeneratorFunc[R, C]) BuildRecord(spec RecordSpec) R {
	return g.Record(spec)
}

// BuildCall calls Call.
func (g GeneratorFunc[R, C]) BuildCall(spec CallSpec) C {
	return g.Call(spec)
}

// Outcome is the observable decision returned by a matcher for one call.
type Outcome struct {
	// Name is the matched recording name, or "" when refused/unmatched.
	Name string
	// Refused reports whether the call was refused (or not matched).
	Refused bool
	// MarkedUsed lists recording names marked used (either newly marked or the
	// cumulative used set, as long as fast and full follow the same convention).
	MarkedUsed []string
}

// Runner executes live calls against a prepared recording set.
type Runner[C any] interface {
	Match(phase Phase, testID string, call C) Outcome
}

// RunnerFunc adapts a plain function into a Runner[C].
type RunnerFunc[C any] func(phase Phase, testID string, call C) Outcome

// Match calls f.
func (f RunnerFunc[C]) Match(phase Phase, testID string, call C) Outcome {
	return f(phase, testID, call)
}

// Matcher stages a recording set and returns a Runner that serves calls
// against it. Compare passes independent recording slices to fast and full.
type Matcher[R, C any] func(records []R) Runner[C]

// Options customizes CompareWithOptions. Zero fields use the defaults
// (DefaultSizes, AllUsageStates, AllPhases, DefaultTotalCalls, DefaultSeed).
type Options struct {
	Sizes       []int
	UsageStates []UsageState
	Phases      []Phase
	TotalCalls  int
	Seed        int64
}

func (o Options) normalized() Options {
	out := o
	if len(out.Sizes) == 0 {
		out.Sizes = slices.Clone(DefaultSizes)
	}
	if len(out.UsageStates) == 0 {
		out.UsageStates = slices.Clone(AllUsageStates)
	}
	if len(out.Phases) == 0 {
		out.Phases = slices.Clone(AllPhases)
	}
	if out.TotalCalls <= 0 {
		out.TotalCalls = DefaultTotalCalls
	}
	if out.Seed == 0 {
		out.Seed = DefaultSeed
	}
	return out
}

// Compare runs differential equivalence checks between fast and full across
// DefaultSizes (1, 2, 64, 65, 300, 5,000), all three initial usage states
// (unused, used, half_used), all four replay phases (start, inside_test,
// between_tests, next_test_open), and 20,000 generated calls covering all
// eight value shapes. On the first mismatch in recording Name, Refused, or
// MarkedUsed, Compare shrinks the counterexample and fails t with the smallest
// reproducing case.
func Compare[R, C any](t testing.TB, fast, full Matcher[R, C], gen Generator[R, C]) {
	t.Helper()
	CompareWithOptions(t, fast, full, gen, Options{})
}

// CompareWithOptions is Compare with custom Options.
func CompareWithOptions[R, C any](t testing.TB, fast, full Matcher[R, C], gen Generator[R, C], opts Options) {
	t.Helper()
	if fast == nil || full == nil || gen == nil {
		t.Fatalf("fastpathtest.Compare requires non-nil fast, full, and gen")
		return
	}
	cfg := opts.normalized()
	rng := rand.New(rand.NewSource(cfg.Seed))

	scenarios := len(cfg.Sizes) * len(cfg.UsageStates) * len(cfg.Phases)
	baseCalls := cfg.TotalCalls / scenarios
	remCalls := cfg.TotalCalls % scenarios
	if baseCalls == 0 {
		baseCalls = 1
		remCalls = 0
	}

	scenarioIdx := 0
	for _, size := range cfg.Sizes {
		for _, usageState := range cfg.UsageStates {
			for _, phase := range cfg.Phases {
				nCalls := baseCalls
				if scenarioIdx < remCalls {
					nCalls++
				}
				scenarioIdx++

				records := generateRecords(rng, size, usageState)
				calls := generateCalls(rng, records, phase, nCalls)

				div := runSequence(fast, full, gen, records, calls)
				if div == nil {
					continue
				}

				shrunk := shrinkFailure(fast, full, gen, records, calls[:div.callIndex+1])
				t.Fatalf("%s", formatFailure(cfg.Seed, size, usageState, phase, len(calls[:div.callIndex+1]), shrunk))
				return
			}
		}
	}
}

type divergence struct {
	callIndex int
	fastOut   Outcome
	fullOut   Outcome
	reasons   []string
}

func normalizeUsed(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := slices.Clone(in)
	slices.Sort(cp)
	return slices.Compact(cp)
}

func diffOutcomes(fastOut, fullOut Outcome) []string {
	var reasons []string
	if fastOut.Refused != fullOut.Refused {
		reasons = append(reasons, fmt.Sprintf("refused mismatch (fast=%v, full=%v)", fastOut.Refused, fullOut.Refused))
	}
	if fastOut.Name != fullOut.Name {
		reasons = append(reasons, fmt.Sprintf("name mismatch (fast=%q, full=%q)", fastOut.Name, fullOut.Name))
	}
	fastUsed := normalizeUsed(fastOut.MarkedUsed)
	fullUsed := normalizeUsed(fullOut.MarkedUsed)
	if !slices.Equal(fastUsed, fullUsed) {
		reasons = append(reasons, fmt.Sprintf("marked_used mismatch (fast=%v, full=%v)", fastUsed, fullUsed))
	}
	return reasons
}

func buildRecords[R, C any](gen Generator[R, C], specs []RecordSpec) []R {
	out := make([]R, len(specs))
	for i, s := range specs {
		out[i] = gen.BuildRecord(s.Clone())
	}
	return out
}

func runSequence[R, C any](fast, full Matcher[R, C], gen Generator[R, C], records []RecordSpec, calls []CallSpec) *divergence {
	// Build two completely independent recording slices so mutations in fast
	// cannot leak into full (or vice versa).
	fastRunner := fast(buildRecords(gen, records))
	fullRunner := full(buildRecords(gen, records))

	for i, c := range calls {
		fastCall := gen.BuildCall(c.Clone())
		fullCall := gen.BuildCall(c.Clone())

		fastOut := fastRunner.Match(c.Phase, c.TestID, fastCall)
		fullOut := fullRunner.Match(c.Phase, c.TestID, fullCall)
		if reasons := diffOutcomes(fastOut, fullOut); len(reasons) > 0 {
			return &divergence{
				callIndex: i,
				fastOut:   fastOut,
				fullOut:   fullOut,
				reasons:   reasons,
			}
		}
	}
	return nil
}

func generateRecords(rng *rand.Rand, size int, usageState UsageState) []RecordSpec {
	recs := make([]RecordSpec, size)
	// Keep enough group collisions so used/unused ordering and multi-recording
	// buckets are heavily exercised even in large sets.
	groupCount := 1
	switch {
	case size >= 5000:
		groupCount = 40
	case size >= 300:
		groupCount = 16
	case size >= 64:
		groupCount = 8
	case size >= 2:
		groupCount = 2
	}

	for i := 0; i < size; i++ {
		used := false
		switch usageState {
		case UsageUsed:
			used = true
		case UsageHalfUsed:
			// Mix alternating and block-half patterns so both first-half-used
			// and interleaved-used layouts appear.
			if size >= 64 && i%4 == 0 {
				used = i < size/2
			} else {
				used = i%2 == 0
			}
		}

		owner := AllPhases[i%len(AllPhases)]
		testID := testIDForPhase(owner, i)

		// Include all eight value kinds deterministically across the set and
		// ensure each recording carries a rich mix of edge values.
		primaryKind := AllValueKinds[i%len(AllValueKinds)]
		secondaryKind := AllValueKinds[(i*3+1)%len(AllValueKinds)]
		fields := []KV{
			{Key: "primary", Value: genValue(rng, primaryKind, 0)},
			{Key: "secondary", Value: genValue(rng, secondaryKind, 0)},
			{Key: "id", Value: genValue(rng, chooseUUIDKind(i), 0)},
			{Key: "ts", Value: genValue(rng, ValueDate, 0)},
		}
		// Ensure nested maps appear frequently even in 1- and 2-recording sets.
		if i%3 == 0 || size <= 2 {
			fields = append(fields, KV{Key: "nested", Value: genValue(rng, ValueNestedMapReorder, 0)})
		}

		group := i % groupCount
		// Clone an earlier recording's payload periodically so sets with >= 2
		// recordings always contain identical-payload pairs across used and
		// unused states (catching used-vs-unused ordering bugs).
		if i > 0 && (i%5 == 1 || (size == 2 && i == 1)) {
			src := recs[i-1]
			group = src.Group
			fields = cloneKVs(src.Fields)
		}

		recs[i] = RecordSpec{
			Name:   fmt.Sprintf("rec-%05d", i+1),
			Used:   used,
			Group:  group,
			Owner:  owner,
			TestID: testID,
			Fields: fields,
		}
	}
	return recs
}

func chooseUUIDKind(i int) ValueKind {
	if i%2 == 0 {
		return ValueUUIDDashed
	}
	return ValueUUIDUndashed
}

func testIDForPhase(p Phase, idx int) string {
	switch p {
	case PhaseInsideTest:
		return "test-1"
	case PhaseNextTestOpen:
		return fmt.Sprintf("test-%d", 2+(idx%2))
	default:
		return ""
	}
}

func generateCalls(rng *rand.Rand, records []RecordSpec, phase Phase, nCalls int) []CallSpec {
	calls := make([]CallSpec, nCalls)
	nRec := len(records)

	for i := 0; i < nCalls; i++ {
		// Pick target recording with explicit pressure on chunk boundaries
		// (index 0, 63, 64, tail) as well as uniform random picks.
		var target RecordSpec
		switch {
		case nRec > 64 && i%11 == 0:
			target = records[64+rng.Intn(nRec-64)]
		case nRec > 1 && i%13 == 0:
			target = records[nRec-1]
		case i%17 == 0:
			target = records[0]
		default:
			target = records[rng.Intn(nRec)]
		}

		testID := testIDForPhase(phase, i)
		fields := cloneKVs(target.Fields)
		group := target.Group
		kind := "exact"

		switch i % 12 {
		case 0:
			kind = "exact"
		case 1:
			// Reorder nested map keys AND top-level field order.
			kind = "reordered_map"
			for fi := range fields {
				if fields[fi].Value.Kind == ValueNestedMapReorder {
					fields[fi].Value = fields[fi].Value.ReorderMap(rng)
				}
			}
			if len(fields) > 1 {
				fields[0], fields[len(fields)-1] = fields[len(fields)-1], fields[0]
			}
		case 2:
			// Probe null vs empty vs "null" text confusion.
			kind = "null_vs_text"
			switch rng.Intn(3) {
			case 0:
				fields[0].Value = Value{Kind: ValueNull}
			case 1:
				fields[0].Value = Value{Kind: ValueEmpty, Text: ""}
			default:
				fields[0].Value = Value{Kind: ValueText, Text: "null"}
			}
		case 3:
			// Probe dashed vs undashed UUID equivalence/confusion.
			kind = "uuid_dash_toggle"
			for fi := range fields {
				if fields[fi].Value.Kind == ValueUUIDDashed || fields[fi].Value.Kind == ValueUUIDUndashed {
					fields[fi].Value = toggleUUIDDashes(fields[fi].Value)
				}
			}
		case 4:
			// Fresh app-generated UUID (dashed or undashed).
			kind = "fresh_uuid"
			for fi := range fields {
				if fields[fi].Value.Kind == ValueUUIDDashed || fields[fi].Value.Kind == ValueUUIDUndashed {
					fields[fi].Value = genValue(rng, fields[fi].Value.Kind, 0)
				}
			}
		case 5:
			// Different date value.
			kind = "shifted_date"
			for fi := range fields {
				if fields[fi].Value.Kind == ValueDate {
					fields[fi].Value = genValue(rng, ValueDate, 0)
				}
			}
		case 6:
			// Number vs stringified number confusion ("0" vs 0, "42" vs 42).
			kind = "number_vs_text"
			if fields[0].Value.Kind == ValueNumber {
				fields[0].Value = Value{Kind: ValueText, Text: fields[0].Value.String()}
			} else {
				fields[0].Value = Value{Kind: ValueNumber, Int: 0, Number: 0, IsInt: true}
			}
		case 7:
			// Repeat the immediately preceding call to test used-recording order
			// and stateful transitions.
			if i > 0 {
				cp := calls[i-1].Clone()
				cp.Kind = "repeat_prev"
				calls[i] = cp
				continue
			}
			kind = "exact"
		case 8:
			// Completely unrecorded group / never-seen call.
			kind = "unrecorded_group"
			group = 100000 + rng.Intn(1000)
			fields[0].Value = Value{Kind: ValueText, Text: fmt.Sprintf("never-recorded-%d", i)}
		case 9:
			// Known group, mutated payload value (never recorded in that group).
			kind = "unrecorded_value"
			fields[0].Value = Value{Kind: ValueText, Text: fmt.Sprintf("mutated-%d", i)}
		case 10:
			// Empty vs missing-like empty string on secondary field.
			kind = "empty_text"
			if len(fields) > 1 {
				fields[1].Value = Value{Kind: ValueEmpty, Text: ""}
			}
		case 11:
			// Fresh random value of any of the 8 kinds on primary field.
			rk := AllValueKinds[rng.Intn(len(AllValueKinds))]
			kind = "random_" + rk.String()
			fields[0].Value = genValue(rng, rk, 0)
		}

		calls[i] = CallSpec{
			Phase:  phase,
			TestID: testID,
			Group:  group,
			Kind:   kind,
			Fields: fields,
		}
	}
	return calls
}

type shrunkCase struct {
	records []RecordSpec
	calls   []CallSpec
	div     divergence
}

// shrinkFailure minimizes the failing call prefix, the recording set, and the
// fields within them while preserving a fast-vs-full divergence.
func shrinkFailure[R, C any](fast, full Matcher[R, C], gen Generator[R, C], records []RecordSpec, calls []CallSpec) shrunkCase {
	curRecs := cloneRecords(records)
	curCalls := cloneCalls(calls)

	check := func(rs []RecordSpec, cs []CallSpec) *divergence {
		if len(rs) == 0 || len(cs) == 0 {
			return nil
		}
		return runSequence(fast, full, gen, rs, cs)
	}

	curDiv := check(curRecs, curCalls)
	if curDiv == nil {
		// Defensive fallback (should not happen for deterministic matchers).
		return shrunkCase{records: curRecs, calls: curCalls}
	}
	curCalls = curCalls[:curDiv.callIndex+1]

	// Step 1: Shrink call sequence. Most bugs reproduce on the single failing call.
	if len(curCalls) > 1 {
		lastOnly := []CallSpec{curCalls[len(curCalls)-1].Clone()}
		if d := check(curRecs, lastOnly); d != nil {
			curCalls = lastOnly
			curDiv = d
		} else {
			curCalls, curDiv = ddminCalls(curRecs, curCalls, curDiv, check)
		}
	}

	// Step 2: Shrink recording set via delta debugging (O(log N) for 1-record bugs).
	if len(curRecs) > 1 {
		curRecs, curDiv = ddminRecords(curRecs, curCalls, curDiv, check)
	}

	// Step 3: Re-shrink calls now that the recording set is minimal.
	if len(curCalls) > 1 {
		curCalls, curDiv = ddminCalls(curRecs, curCalls, curDiv, check)
	}

	// Step 4: Drop unnecessary fields when only a small number of recordings remain.
	if len(curRecs) <= 8 && len(curCalls) <= 4 {
		curRecs, curCalls, curDiv = shrinkFields(curRecs, curCalls, curDiv, check)
	}

	return shrunkCase{
		records: curRecs,
		calls:   curCalls,
		div:     *curDiv,
	}
}

func cloneRecords(in []RecordSpec) []RecordSpec {
	out := make([]RecordSpec, len(in))
	for i, r := range in {
		out[i] = r.Clone()
	}
	return out
}

func cloneCalls(in []CallSpec) []CallSpec {
	out := make([]CallSpec, len(in))
	for i, c := range in {
		out[i] = c.Clone()
	}
	return out
}

// ddminRecords shrinks records using standard Zeller delta-debugging.
func ddminRecords(
	recs []RecordSpec,
	calls []CallSpec,
	curDiv *divergence,
	check func([]RecordSpec, []CallSpec) *divergence,
) ([]RecordSpec, *divergence) {
	n := 2
	for len(recs) >= 2 {
		chunkSize := (len(recs) + n - 1) / n
		reduced := false

		// Try keeping a single chunk (rapidly shrinks 5,000 -> 1 in ~13 steps).
		for start := 0; start < len(recs); start += chunkSize {
			end := min(start+chunkSize, len(recs))
			sub := recs[start:end]
			if d := check(sub, calls); d != nil {
				recs = cloneRecords(sub)
				curDiv = d
				n = 2
				reduced = true
				break
			}
		}
		if reduced {
			continue
		}

		// Try removing each chunk (handles multi-recording failures like 2-record ordering or 65-item threshold).
		if n > 2 || len(recs) > 2 {
			for start := 0; start < len(recs); start += chunkSize {
				end := min(start+chunkSize, len(recs))
				if start == 0 && end == len(recs) {
					continue
				}
				comp := make([]RecordSpec, 0, len(recs)-(end-start))
				comp = append(comp, recs[:start]...)
				comp = append(comp, recs[end:]...)
				if d := check(comp, calls); d != nil {
					recs = cloneRecords(comp)
					curDiv = d
					n = max(n-1, 2)
					reduced = true
					break
				}
			}
		}
		if reduced {
			continue
		}

		if n >= len(recs) {
			break
		}
		n = min(n*2, len(recs))
	}
	return recs, curDiv
}

// ddminCalls shrinks the call prefix while always keeping the final call.
func ddminCalls(
	recs []RecordSpec,
	calls []CallSpec,
	curDiv *divergence,
	check func([]RecordSpec, []CallSpec) *divergence,
) ([]CallSpec, *divergence) {
	if len(calls) <= 1 {
		return calls, curDiv
	}
	prefix := calls[:len(calls)-1]
	last := calls[len(calls)-1]

	n := 2
	for len(prefix) >= 1 {
		if len(prefix) == 1 {
			onlyLast := []CallSpec{last.Clone()}
			if d := check(recs, onlyLast); d != nil {
				return onlyLast, d
			}
			break
		}
		chunkSize := (len(prefix) + n - 1) / n
		reduced := false

		// Try keeping one chunk of prefix + last.
		for start := 0; start < len(prefix); start += chunkSize {
			end := min(start+chunkSize, len(prefix))
			cand := make([]CallSpec, 0, end-start+1)
			cand = append(cand, prefix[start:end]...)
			cand = append(cand, last)
			if d := check(recs, cand); d != nil {
				prefix = cloneCalls(cand[:d.callIndex])
				last = cand[d.callIndex].Clone()
				curDiv = d
				n = 2
				reduced = true
				break
			}
		}
		if reduced {
			continue
		}

		// Try dropping one chunk of prefix.
		for start := 0; start < len(prefix); start += chunkSize {
			end := min(start+chunkSize, len(prefix))
			cand := make([]CallSpec, 0, len(prefix)-(end-start)+1)
			cand = append(cand, prefix[:start]...)
			cand = append(cand, prefix[end:]...)
			cand = append(cand, last)
			if d := check(recs, cand); d != nil {
				prefix = cloneCalls(cand[:d.callIndex])
				last = cand[d.callIndex].Clone()
				curDiv = d
				n = max(n-1, 2)
				reduced = true
				break
			}
		}
		if reduced {
			continue
		}

		if n >= len(prefix) {
			break
		}
		n = min(n*2, len(prefix))
	}

	out := make([]CallSpec, 0, len(prefix)+1)
	out = append(out, prefix...)
	out = append(out, last)
	return out, curDiv
}

func shrinkFields(
	recs []RecordSpec,
	calls []CallSpec,
	curDiv *divergence,
	check func([]RecordSpec, []CallSpec) *divergence,
) ([]RecordSpec, []CallSpec, *divergence) {
	// Collect distinct field keys present across remaining records and calls.
	seen := map[string]bool{}
	var keys []string
	for _, r := range recs {
		for _, kv := range r.Fields {
			if !seen[kv.Key] {
				seen[kv.Key] = true
				keys = append(keys, kv.Key)
			}
		}
	}
	for _, c := range calls {
		for _, kv := range c.Fields {
			if !seen[kv.Key] {
				seen[kv.Key] = true
				keys = append(keys, kv.Key)
			}
		}
	}

	for _, key := range keys {
		candRecs := dropFieldFromRecords(recs, key)
		candCalls := dropFieldFromCalls(calls, key)
		if d := check(candRecs, candCalls); d != nil {
			recs = candRecs
			calls = candCalls
			curDiv = d
		}
	}
	return recs, calls, curDiv
}

func dropFieldFromRecords(recs []RecordSpec, key string) []RecordSpec {
	out := cloneRecords(recs)
	for i := range out {
		out[i].Fields = dropKV(out[i].Fields, key)
	}
	return out
}

func dropFieldFromCalls(calls []CallSpec, key string) []CallSpec {
	out := cloneCalls(calls)
	for i := range out {
		out[i].Fields = dropKV(out[i].Fields, key)
	}
	return out
}

func dropKV(in []KV, key string) []KV {
	if len(in) == 0 {
		return nil
	}
	out := make([]KV, 0, len(in))
	for _, kv := range in {
		if kv.Key != key {
			out = append(out, kv)
		}
	}
	return out
}

func formatFailure(seed int64, origSize int, origUsage UsageState, origPhase Phase, origCalls int, s shrunkCase) string {
	var b strings.Builder
	fmt.Fprintf(&b, "fastpathtest: fast path diverged from full path (%s)\n", strings.Join(s.div.reasons, "; "))
	fmt.Fprintf(&b, "  seed=%d original=(size=%d usage=%s phase=%s calls=%d) shrunk=(records=%d calls=%d)\n",
		seed, origSize, origUsage, origPhase, origCalls, len(s.records), len(s.calls))
	fmt.Fprintf(&b, "  fast: name=%q refused=%v marked_used=%v\n",
		s.div.fastOut.Name, s.div.fastOut.Refused, normalizeUsed(s.div.fastOut.MarkedUsed))
	fmt.Fprintf(&b, "  full: name=%q refused=%v marked_used=%v\n",
		s.div.fullOut.Name, s.div.fullOut.Refused, normalizeUsed(s.div.fullOut.MarkedUsed))

	const maxPrintRecords = 10
	fmt.Fprintf(&b, "  minimal records (%d):\n", len(s.records))
	for i, r := range s.records {
		if i >= maxPrintRecords {
			fmt.Fprintf(&b, "    ... (%d more records omitted)\n", len(s.records)-maxPrintRecords)
			break
		}
		fmt.Fprintf(&b, "    [%d] name=%s used=%v group=%d owner=%s test=%q fields=%s\n",
			i, r.Name, r.Used, r.Group, r.Owner, r.TestID, string(FieldsJSON(r.Fields)))
	}

	fmt.Fprintf(&b, "  minimal calls (%d):\n", len(s.calls))
	for i, c := range s.calls {
		marker := " "
		if i == s.div.callIndex {
			marker = ">"
		}
		fmt.Fprintf(&b, "   %s[%d] phase=%s test=%q group=%d kind=%s fields=%s\n",
			marker, i, c.Phase, c.TestID, c.Group, c.Kind, string(FieldsJSON(c.Fields)))
	}
	return b.String()
}
