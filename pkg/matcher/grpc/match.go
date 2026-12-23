// Package grpc provides gRPC response matching functionality
package grpc

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k0kubun/pp/v3"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// MatchOption tunes Match without changing its signature.
type MatchOption func(*matchOptions)

type matchOptions struct {
	noPassLine bool
	// unordered names, by field-number path, the repeated fields whose
	// elements compare in any order even when order is kept (WithUnorderedFields).
	unordered map[string]bool
	// packed names, by field-number path, the repeated scalar fields, each
	// by its shape, compared as their elements, however packed
	// (WithPackedFieldSet).
	packed map[string]models.GrpcFieldShape
	// decode shows a recorded body with field names, for grading a body
	// difference as a JSON one (WithAssessmentDecoder); nil: none.
	decode func(expected, actual string) (expJSON, actJSON string, ok bool)
	// warnOnce says whether a warning keyed so is new (WithWarnOnce); nil:
	// once per process.
	warnOnce func(key string) bool
	// console is where the comparison's lines go (WithConsole); nil, the
	// default, prints nothing.
	console io.Writer
	// autoHeaderNoise forgives value drift on per-call volatile metadata
	// (WithAutoHeaderNoise).
	autoHeaderNoise bool
	// envRewrites carries auto-replay admission-rewritten env var pairs
	// (WithEnvRewrites); nil outside auto-replay.
	envRewrites []models.EnvRewrite
	// noiseGuards are fields noise written by field name holds to value
	// patterns (WithNoiseGuards); namesPlaced says the replay read those
	// names with a schema.
	noiseGuards map[string]models.NoiseGuard
	namesPlaced bool
}

// out is o's console, io.Discard for none.
func (o matchOptions) out() io.Writer {
	if o.console == nil {
		return io.Discard
	}
	return o.console
}

// messageCountUnit ends the values of a stream's message-count row, the one
// GrpcLength row that counts messages (the others are a message's length):
// IsMessageCountRow tells it apart.
const messageCountUnit = " message(s)"

// IsMessageCountRow reports whether b is a stream's message-count row: a
// difference in it is answered by no body noise.
func IsMessageCountRow(b models.BodyResult) bool {
	return b.Type == models.GrpcLength && strings.HasSuffix(b.Expected, messageCountUnit)
}

// WithConsole makes w the console the comparison writes its lines to: the
// "Testrun passed" and "Testrun failed" lines and a failure's diff, which
// names the expected and actual messages whole. With none, or a nil w, it
// prints nothing, as the HTTP matcher's WithConsole.
func WithConsole(w io.Writer) MatchOption {
	return func(o *matchOptions) { o.console = w }
}

// WithUnorderedFields names, by field-number path ("5", "2.4"), repeated
// fields whose elements compare in any order even when order is kept: a map's
// entries, which protobuf gives no order (Go marshals them in random order).
// A schema knows which fields are maps; protoscope text does not.
func WithUnorderedFields(paths []string) MatchOption {
	return func(o *matchOptions) {
		if len(paths) == 0 {
			return
		}
		o.unordered = make(map[string]bool, len(paths))
		for _, p := range paths {
			o.unordered[p] = true
		}
	}
}

// WithUnorderedFieldSet is WithUnorderedFields for a set built once (a caller
// comparing many bodies of one schema). The set is read, never written.
func WithUnorderedFieldSet(set map[string]bool) MatchOption {
	return func(o *matchOptions) {
		if len(set) > 0 {
			o.unordered = set
		}
	}
}

// WithPackedFieldSet names, by field-number path, the repeated scalar fields
// (a schema knows them; protoscope text does not), each by its shape: such a
// list -- packed in one or more records, or written one element per line --
// compares as its elements, as a JSON array of scalars does, however it was
// packed or split into records, each element's own bytes compared: in order
// when order is kept (both encodings are the same list to a parser), in any
// order when it is ignored. The set is read, never
// written.
func WithPackedFieldSet(set map[string]models.GrpcFieldShape) MatchOption {
	return func(o *matchOptions) {
		if len(set) > 0 {
			o.packed = set
		}
	}
}

// WithAssessmentDecoder gives the comparison a way to read both bodies with
// field names, so a body difference is graded as the JSON comparison grades
// one (a value change is not a broken schema). It never decides the verdict,
// which stays the field-number comparison's.
func WithAssessmentDecoder(decode func(expected, actual string) (expJSON, actJSON string, ok bool)) MatchOption {
	return func(o *matchOptions) { o.decode = decode }
}

// WithWarnOnce lets the caller scope a warning the comparison says once (an
// invalid noise pattern): first(key) reports whether key is new. A replay
// passes its own, so each run says it once; without one it is said once per
// process.
func WithWarnOnce(first func(key string) bool) MatchOption {
	return func(o *matchOptions) { o.warnOnce = first }
}

// WithAutoHeaderNoise forgives a VALUE difference on response metadata the
// server mints fresh on every call (the date, request and correlation ids,
// distributed-trace ids: models.IsVolatileResponseHeader), as the HTTP
// matcher's option of the same name does for an HTTP answer's headers.
// Presence is still asserted: one only one side carries stays a difference.
// Off unless the caller asks.
func WithAutoHeaderNoise(enabled bool) MatchOption {
	return func(o *matchOptions) { o.autoHeaderNoise = enabled }
}

// WithEnvRewrites supplies admission-rewritten environment variable pairs for
// auto-replay gRPC response matching via the enterprise envrewrite hook. Never
// set outside auto-replay.
func WithEnvRewrites(rewrites []models.EnvRewrite) MatchOption {
	return func(o *matchOptions) {
		if len(rewrites) > 0 {
			o.envRewrites = rewrites
		}
	}
}

// WithNoiseGuards names the body fields noise written by field name holds to
// value patterns, by field-number path (models.BodyResult.NoiseGuards). The
// replay reads them with the schema; the comparison itself does not use
// them: a translated entry is on the test case already, and one left
// untranslated (Unapplied) holds nothing.
//
// Given, it also says the names were read with a schema: with none, a body
// noise entry with patterns that names a field by name is unplaced
// (models.BodyResult.UnplacedNoise).
func WithNoiseGuards(guards map[string]models.NoiseGuard) MatchOption {
	return func(o *matchOptions) { o.noiseGuards, o.namesPlaced = guards, true }
}

// WithoutPassLine says the caller has already failed the test case on its
// own (a template variable's place the answer does not satisfy): a
// comparison that matches then prints no "Testrun passed" line for it.
func WithoutPassLine() MatchOption {
	return func(o *matchOptions) { o.noPassLine = true }
}

// Match compares an expected gRPC response with an actual response and returns whether they match
// along with detailed comparison results
func Match(tc *models.TestCase, actualResp *models.GrpcResp, noiseConfig map[string]map[string][]string, ignoreOrdering bool, logger *zap.Logger, emitFailureLogs bool, opts ...MatchOption) (bool, *models.Result) {
	var mo matchOptions
	for _, opt := range opts {
		opt(&mo)
	}
	if logger == nil {
		logger = zap.NewNop()
	}

	// When the test case carries assertions (anything beyond the noise entry),
	// evaluate them in place of the ordinary comparison before running or
	// printing any comparison output. This mirrors pkg/matcher/http/match.go:
	// no contradictory pass/fail banners, no spurious comparison warnings, and
	// honours emitFailureLogs, WithConsole, and WithoutPassLine.
	if AssertionsReplaceComparison(tc) {
		pass, res := AssertionMatch(tc, actualResp, zap.NewNop())
		if emitFailureLogs {
			if pass {
				if !mo.noPassLine {
					printPassLine(tc, logger, mo.out())
				}
			} else {
				printFailLine(tc, logger, mo.out())
				AssertionMatch(tc, actualResp, logger)
			}
		}
		return pass, res
	}

	// Honour the configured test.ignoreOrdering (true by default).
	ignoreOrdering = matcher.ResponseIgnoreOrdering(ignoreOrdering)
	expectedResp := tc.GrpcResp
	result := &models.Result{
		HeadersResult: make([]models.HeaderResult, 0),
		BodyResult:    make([]models.BodyResult, 0),
		TrailerResult: make([]models.HeaderResult, 0),
	}
	currentRisk := models.None
	var currentCategories []models.FailureCategory

	// Local variables to track overall match status
	differences := make(map[string]grpcDiff)

	// The HeadersResult row of each header difference key, so noise that
	// excuses a header marks its row matched; headers are graded after noise.
	headerRows := map[string]int{}

	// Only compare :status in pseudo headers
	if expectedStatus, ok := expectedResp.Headers.PseudoHeaders[":status"]; ok {
		actualStatus, exists := actualResp.Headers.PseudoHeaders[":status"]
		headerResult := models.HeaderResult{
			Expected: models.Header{
				Key:   ":status",
				Value: []string{expectedStatus},
			},
			Actual: models.Header{
				Key:   ":status",
				Value: []string{},
			},
		}

		if !exists {
			differences["headers.pseudo_headers.:status"] = grpcDiff{
				Expected: expectedStatus,
				Actual:   "",
				Message:  "missing status header in response",
				missing:  true,
			}
			headerResult.Normal = false
			// :status is the HTTP/2 transport-layer header (always 200 for gRPC);
			// do not classify its absence as StatusCodeChanged — the real gRPC
			// status is compared below via the grpc-status trailer.
		} else {
			headerResult.Actual.Value = []string{actualStatus}
			headerResult.Normal = expectedStatus == actualStatus

			if !headerResult.Normal {
				differences["headers.pseudo_headers.:status"] = grpcDiff{
					Expected: expectedStatus,
					Actual:   actualStatus,
					Message:  "status header value mismatch",
				}
			}
		}

		headerRows["headers.pseudo_headers.:status"] = len(result.HeadersResult)
		result.HeadersResult = append(result.HeadersResult, headerResult)
	}

	// Compare 'content-type' in ordinary headers
	if expectedContentType, ok := expectedResp.Headers.OrdinaryHeaders["content-type"]; ok {
		actualContentType, exists := actualResp.Headers.OrdinaryHeaders["content-type"]
		headerResult := models.HeaderResult{
			Expected: models.Header{
				Key:   "content-type",
				Value: []string{expectedContentType},
			},
			Actual: models.Header{
				Key:   "content-type",
				Value: []string{},
			},
		}

		if !exists {
			differences["headers.ordinary_headers.content-type"] = grpcDiff{
				Expected: expectedContentType,
				Actual:   "",
				Message:  "missing content-type header in response",
				missing:  true,
			}
			headerResult.Normal = false
		} else {
			headerResult.Actual.Value = []string{actualContentType}

			// Split the header strings by comma to handle potential multi-valued headers
			// represented as a single string. This makes the order-ignoring comparison meaningful.
			expectedParts := strings.Split(expectedContentType, ",")
			for i := range expectedParts {
				expectedParts[i] = strings.TrimSpace(expectedParts[i])
			}

			actualParts := strings.Split(actualContentType, ",")
			for i := range actualParts {
				actualParts[i] = strings.TrimSpace(actualParts[i])
			}

			normalize := func(s string) string {
				return strings.TrimSpace(strings.Split(s, "+")[0])
			}

			headerResult.Normal = normalize(expectedContentType) == normalize(actualContentType)

			if !headerResult.Normal {
				differences["headers.ordinary_headers.content-type"] = grpcDiff{
					Expected: expectedContentType,
					Actual:   actualContentType,
					Message:  "content-type header value mismatch",
				}
			}
		}
		headerRows["headers.ordinary_headers.content-type"] = len(result.HeadersResult)
		result.HeadersResult = append(result.HeadersResult, headerResult)
	}

	// The rest of the answer's metadata, as an HTTP answer's headers are
	// compared: every custom header and trailer the recording carries, and
	// grpc-message, the status message. A Trailers-Only recording (one header
	// block that ended the call, grpc-status in it) has no headers apart from
	// its trailers: grpc-go hands that block to its caller as the trailers,
	// so it is compared there, once.
	//
	// A recording with no grpc-status anywhere lost its trailers to the
	// recorder (keploy before v3.6.148 did, for trailers split across
	// CONTINUATION frames): what the answer's trailers carry has nothing to
	// be compared with, so only its status is (below).
	trailerRows := map[string]int{}
	expectedTrailers := expectedResp.TrailersAsRead().OrdinaryHeaders
	if _, trailersOnly := expectedResp.Headers.OrdinaryHeaders["grpc-status"]; !trailersOnly {
		compareMetadata(false, expectedResp.Headers.OrdinaryHeaders, actualResp.Headers.OrdinaryHeaders, differences, &result.HeadersResult, headerRows)
	}
	if _, kept := expectedTrailers["grpc-status"]; kept {
		compareMetadata(true, expectedTrailers, actualResp.Trailers.OrdinaryHeaders, differences, &result.TrailerResult, trailerRows)
		compareStatusMessage(expectedTrailers, actualResp.Trailers.OrdinaryHeaders, differences, &result.TrailerResult, trailerRows)
	}

	// Handle noise configuration first - needed for JSON comparison
	noise := tc.Noise

	// Copy before merging: noiseConfig is the caller's long-lived global map.
	var (
		bodyNoise   = matcher.CloneNoiseMap(noiseConfig["body"])
		headerNoise = matcher.CloneNoiseMap(noiseConfig["header"]) // need to handle noisy header separately (not implemented yet for grpc)
	)

	// Merge test-case-specific noise with global noise (similar to HTTP matcher).
	// TODO: gRPC has never honoured the whole-body skip sentinel that the HTTP
	// matcher applies, so skipBody is dropped here to preserve that behaviour.
	tcBodyNoise, tcHeaderNoise, _ := matcher.SplitNoise(noise, logger)
	for field, regexArr := range tcBodyNoise {
		bodyNoise[field] = regexArr
	}
	for field, regexArr := range tcHeaderNoise {
		headerNoise[field] = regexArr
	}

	// Compare the body POSITIONALLY, one length-prefixed message at a time.
	//
	// Order is the entire semantic content of a stream, so comparison has to
	// be by position. Concatenating messages into one string and diffing that
	// would let a stream replayed in reverse order match, and so would routing
	// a multi-message body through CanonicalizeTopLevelBlocks, which sorts
	// sibling blocks.
	expMsgs := expectedResp.AllMessages()
	actMsgs := actualResp.AllMessages()

	// The COUNT gets its own verdict. Comparing only min(len(exp), len(act))
	// and calling that a match means a server returning 3 of 5 recorded
	// messages passes — strictly worse than not supporting streams, because
	// the user now believes streams are covered.
	// The BodyResult row of each body difference key, so noise that excuses
	// a key marks its row matched.
	bodyRows := map[string]int{}
	if len(expMsgs) != len(actMsgs) {
		differences["body.message_count"] = grpcDiff{
			Expected: fmt.Sprintf("%d", len(expMsgs)),
			Actual:   fmt.Sprintf("%d", len(actMsgs)),
			Message:  "gRPC message count mismatch",
			number:   true,
		}
		bodyRows["body.message_count"] = len(result.BodyResult)
		result.BodyResult = append(result.BodyResult, models.BodyResult{
			Normal:   false,
			Type:     models.GrpcLength,
			Expected: fmt.Sprintf("%d"+messageCountUnit, len(expMsgs)),
			Actual:   fmt.Sprintf("%d"+messageCountUnit, len(actMsgs)),
		})
		// Graded below, once noise has had its say.
	}

	// Keys stay UNPREFIXED while both sides carry a single message, which is
	// every recording made before streams were representable. A user's
	// assertions.noise holds the bare string `body.decoded_data`, and the
	// report reader keys off these too, so unary comparison must emit exactly
	// the keys it always did.
	indexed := useIndexedKeys(expMsgs, actMsgs)

	compareCount := len(expMsgs)
	if len(actMsgs) < compareCount {
		compareCount = len(actMsgs)
	}

	// Carried out for the diff shown: the FIRST message whose difference
	// noise leaves standing, which is the one the user needs to look at
	// (chosen after noise).
	var jsonComparisonResult matcher.JSONComparisonResult

	expRef := grpcExpRef(tc)
	cmps := make([]msgComparison, 0, compareCount)
	for msgIdx := 0; msgIdx < compareCount; msgIdx++ {
		cmp := compareGrpcMessage(msgIdx, indexed, expMsgs[msgIdx], actMsgs[msgIdx],
			differences, result, bodyNoise, expRef, ignoreOrdering, canonOrder{unordered: mo.unordered, packed: mo.packed}, mo.warnOnce, logger)
		for k, i := range cmp.rows {
			bodyRows[k] = i
		}
		cmps = append(cmps, cmp)
	}
	// Each message's row carries the fields pattern noise held it to, for a
	// learner (models.BodyResult.NoiseGuards).
	guards := noiseGuards(bodyNoise, tc.Noise, mo.noiseGuards)
	var unplaced []string
	if !mo.namesPlaced {
		unplaced = unplacedNoise(tc.Noise)
	}
	if guards != nil || unplaced != nil {
		for i := range result.BodyResult {
			if result.BodyResult[i].Type == models.GrpcData {
				result.BodyResult[i].NoiseGuards = guards
				result.BodyResult[i].UnplacedNoise = unplaced
			}
		}
	}

	// Apply noise configuration to ignore specified differences. An entry
	// with no patterns excuses its field whole. An entry with patterns lets
	// the field vary only within them: it excuses a difference only when the
	// recorded and the live value each match one, and never a field the
	// answer lacks; otherwise the field is compared, and the reason names
	// it, the patterns and the side outside them.
	var (
		patternWhys           []string
		keptHeader, keptField bool // a header, a body field a pattern kept
		keptPaths             = map[string]bool{}
	)
	for path, diff := range differences {
		field, pats, found := grpcNoiseEntry(path, bodyNoise, headerNoise)
		if !found {
			continue
		}
		if why := grpcPatternWhy(field, pats, diff); why != "" {
			patternWhys = append(patternWhys, why)
			keptPaths[path] = true
			if strings.HasPrefix(path, "headers.") || strings.HasPrefix(path, "trailers.") {
				keptHeader = true
			} else {
				keptField = true
			}
			continue
		}
		delete(differences, path)
		// Excused: its row reads as matched, as an excused HTTP body's does,
		// so a reader of the rows never takes it for the difference that failed.
		if i, ok := bodyRows[path]; ok {
			result.BodyResult[i].Normal = true
		}
		if i, ok := headerRows[path]; ok {
			result.HeadersResult[i].Normal = true
		}
		if i, ok := trailerRows[path]; ok {
			result.TrailerResult[i].Normal = true
		}
	}
	sort.Strings(patternWhys)

	// Case 37n: forgive unlearned time-shaped gRPC headers and trailers by
	// exact block and key when both sides carry time values and no explicit or
	// learned noise pattern kept that path.
	forgiveUnlearnedTimeMetadata(tc, differences, keptPaths, headerRows, trailerRows, result)

	// A value the server mints fresh on every call (the date, a request or
	// trace id) is forgiven, as the HTTP matcher forgives it
	// (WithAutoHeaderNoise): only a value that differs on both sides, never
	// one only one side carries, and never one the user's own pattern kept.
	if mo.autoHeaderNoise {
		for path, diff := range differences {
			if !isMetadataDiffKey(path) || keptPaths[path] || diff.missing {
				continue
			}
			name, ok := grpcMetadataName(path)
			if !ok {
				continue
			}
			row, inRow := headerRows[path], true
			rows := result.HeadersResult
			if strings.HasPrefix(path, "trailers.") {
				row, inRow = trailerRows[path]
				rows = result.TrailerResult
			}
			if !inRow || rows[row].Expected.Value == nil || rows[row].Actual.Value == nil || !models.IsVolatileResponseHeader(name) {
				continue
			}
			delete(differences, path)
			rows[row].Normal = true
		}
	}

	if len(mo.envRewrites) > 0 && len(differences) > 0 {
		var grpcDiffs []envrewrite.GRPCResponseDiff
		for path, diff := range differences {
			if keptPaths[path] {
				continue
			}
			switch {
			case isMetadataDiffKey(path):
				var (
					name   string
					prefix string
					row    int
					inRow  bool
					rows   []models.HeaderResult
				)
				if cut, ok := strings.CutPrefix(path, "trailers."); ok {
					name, prefix = cut, "trailer."
					row, inRow = trailerRows[path]
					rows = result.TrailerResult
				} else if cut, ok := strings.CutPrefix(path, "headers.ordinary_headers."); ok {
					name, prefix = cut, "header."
					row, inRow = headerRows[path]
					rows = result.HeadersResult
				} else {
					continue
				}
				// Never excuse a protected header/trailer or an unexpected
				// header/trailer absent from the recording.
				if models.IsProtectedHeader(name) || !inRow || rows[row].Expected.Value == nil {
					continue
				}
				grpcDiffs = append(grpcDiffs, envrewrite.GRPCResponseDiff{
					Key:      path,
					Field:    prefix + name,
					Expected: diff.Expected,
					Actual:   diff.Actual,
					Missing:  diff.missing,
				})
			case strings.HasPrefix(path, "body.") && strings.HasSuffix(path, "decoded_data"):
				d := envrewrite.GRPCResponseDiff{
					Key:       path,
					Field:     "body",
					Expected:  diff.Expected,
					Actual:    diff.Actual,
					BodyNoise: bodyNoise,
				}
				if mo.decode != nil {
					if ej, aj, ok := mo.decode(diff.Expected, diff.Actual); ok {
						d.ExpJSON = ej
						d.ActJSON = aj
					}
				}
				grpcDiffs = append(grpcDiffs, d)
			}
		}
		protectedHeaders := snapshotProtectedGRPCHeaderRows(result.HeadersResult)
		protectedTrailers := snapshotProtectedGRPCHeaderRows(result.TrailerResult)
		for _, path := range envrewrite.ApplyGRPCResponse(result, grpcDiffs, ignoreOrdering, mo.envRewrites) {
			if isProtectedGRPCMetadataPath(path) {
				continue
			}
			delete(differences, path)
			if i, ok := bodyRows[path]; ok && i < len(result.BodyResult) {
				result.BodyResult[i].Normal = true
			}
			if i, ok := headerRows[path]; ok && i < len(result.HeadersResult) {
				result.HeadersResult[i].Normal = true
			}
			if i, ok := trailerRows[path]; ok && i < len(result.TrailerResult) {
				result.TrailerResult[i].Normal = true
			}
		}
		result.HeadersResult = restoreProtectedGRPCHeaderRows(result.HeadersResult, protectedHeaders)
		result.TrailerResult = restoreProtectedGRPCHeaderRows(result.TrailerResult, protectedTrailers)
		if len(result.EnvNoise) > 0 {
			kept := result.EnvNoise[:0]
			for _, hit := range result.EnvNoise {
				if isProtectedGRPCEnvNoiseField(hit.Field) {
					continue
				}
				kept = append(kept, hit)
			}
			if len(kept) == 0 {
				result.EnvNoise = nil
			} else {
				result.EnvNoise = kept
			}
		}
	}

	// A content-type noise left standing is a changed header: the body may
	// no longer be the protobuf the call returns.
	if _, kept := differences["headers.ordinary_headers.content-type"]; kept {
		currentRisk = models.High
		currentCategories = append(currentCategories, models.HeaderChanged)
	}

	// A message whose data noise excused excuses its length too: the length
	// follows the data, as it is forgiven when the data are identical. Never
	// a length the user's own pattern kept: that is theirs to say.
	for _, c := range cmps {
		if _, kept := differences[c.dataKey]; kept || c.decodedNormal || keptPaths[c.lengthKey] {
			continue
		}
		if _, ok := differences[c.lengthKey]; ok {
			delete(differences, c.lengthKey)
			if i, ok := bodyRows[c.lengthKey]; ok {
				result.BodyResult[i].Normal = true
			}
		}
	}

	// Only a body difference noise left standing is graded: a message count
	// or a message it excused is no part of the failure. The message graded
	// is the first whose difference stands.
	_, countKept := differences["body.message_count"]
	if countKept {
		currentRisk = models.High
		currentCategories = append(currentCategories, models.SchemaBroken)
	}
	// A compression flag that differs, the user's pattern aside (graded with
	// the patterns below): graded once the body is, as a pattern-kept one.
	compressionStands := false
	for path := range differences {
		if strings.HasPrefix(path, "body.") && strings.HasSuffix(path, "compression_flag") && !keptPaths[path] {
			compressionStands = true
			break
		}
	}
	// The HTTP/2 :status (a proxy's answer, not the service's grpc-status)
	// that differs, the user's pattern aside (graded with the patterns below):
	// a changed header, never a failure with no grade.
	if _, kept := differences["headers.pseudo_headers.:status"]; kept && !keptPaths["headers.pseudo_headers.:status"] {
		currentRisk = matcher.MaxRisk(currentRisk, models.Medium)
		currentCategories = append(currentCategories, models.HeaderChanged)
	}
	// A custom header or trailer, or grpc-message, that differs, the user's
	// pattern aside (graded with the patterns below): a changed header, as
	// the HTTP matcher grades one.
	for path := range differences {
		if isMetadataDiffKey(path) && !keptPaths[path] {
			currentRisk = matcher.MaxRisk(currentRisk, models.Medium)
			currentCategories = append(currentCategories, models.HeaderChanged)
			break
		}
	}
	// reorderedOnly: every message whose difference stands differs only in a
	// repeated field's order, and the stream has as many messages as
	// recorded (or noise excused the count). One message with a real change
	// makes the body a real change, whichever message differed first.
	decodedDataNormal := true
	reorderedOnly := !countKept
	var standing [][2]string // each message whose difference stands, as compared
	for _, c := range cmps {
		if _, kept := differences[c.dataKey]; !kept {
			continue
		}
		standing = append(standing, [2]string{c.expected, c.actual})
		if !c.reorderedOnly {
			reorderedOnly = false
		}
		if decodedDataNormal {
			decodedDataNormal = false
			jsonComparisonResult = c.json
		}
	}

	// Compare grpc-status trailer — this is the canonical gRPC status code.
	// HTTP/2:status (always 200 for gRPC) is transport framing and must not be
	// used as the gRPC status; grpc-status: 0 = OK, non-zero = error.
	//
	// The recording's status is read as a gRPC client reads it, with the exact
	// serving or off: off its trailers when it has any, else off its one header
	// block when that block carries grpc-status, a Trailers-Only answer
	// (models.GrpcResp.TrailersAsRead). The answer's status is as keploy's replay
	// client, grpc-go, read it (pkg.SimulateGRPC), or the recording's own where
	// the app sent none (a stream it held open).
	expectedStatusText := expectedResp.TrailersAsRead().OrdinaryHeaders["grpc-status"]
	actualStatusText := actualResp.Trailers.OrdinaryHeaders["grpc-status"]
	// an answer with no grpc-status is not an OK answer (provenGrpcStatusMatch).
	expectedGrpcStatus := provenGrpcStatusCode(expectedStatusText)
	actualGrpcStatus := provenGrpcStatusCode(actualStatusText)
	statusNormal := provenGrpcStatusMatch(expectedStatusText, actualStatusText)
	statusDiff := grpcDiff{
		Expected: shownGrpcStatus(expectedStatusText),
		Actual:   shownGrpcStatus(actualStatusText),
		Message:  "grpc-status mismatch",
	}
	if _, inHeaders := expectedResp.Headers.OrdinaryHeaders["grpc-status"]; expectedStatusText == "" && !inHeaders && !statusNormal && emitFailureLogs {
		logger.Warn("the recorded answer has no grpc-status, in its trailers or its headers, which a gRPC client reads as an error, so it matches no answer that carries a status; "+
			"record the test case again if its recorder lost the status (keploy before v3.6.148 did, for trailers split across CONTINUATION frames)",
			zap.String("testcase", tc.Name))
	}
	result.StatusCode = models.IntResult{
		Normal:   statusNormal,
		Expected: expectedGrpcStatus,
		Actual:   actualGrpcStatus,
	}
	if !result.StatusCode.Normal {
		differences["trailers.grpc-status"] = statusDiff
		currentRisk = models.High
		currentCategories = append(currentCategories, models.StatusCodeChanged)
	}

	// Calculate final match status based on remaining differences.
	//
	// The grpc-status comparison above MUST stay above this line. It was
	// below it, so its difference was written after `matched` had already
	// been decided: a response with a byte-identical body whose grpc-status
	// flipped 0 -> 13 set result.StatusCode.Normal=false and still returned
	// matched=true, printing "Testrun passed" for a failed RPC. Moving it up
	// also gets the mismatch into the diff the user is shown, which it was
	// previously excluded from.
	matched := len(differences) == 0

	if !matched {
		// Display differences to the user, similar to HTTP matcher
		logDiffs := matcher.NewDiffsPrinterOut(mo.console, tc.Name)
		newLogger := pp.New()
		newLogger.SetOutput(mo.out())
		newLogger.WithLineInfo = false
		newLogger.SetColorScheme(models.GetFailingColorScheme())
		var logs = ""

		logs = logs + newLogger.Sprintf("Testrun failed for testcase with id: %s\n\n--------------------------------------------------------------------\n\n", tc.Name)

		// Display gRPC differences
		if len(differences) > 0 {
			for path, diff := range differences {
				if strings.HasPrefix(path, "headers.") {
					// Header differences
					header := strings.TrimPrefix(path, "headers.")
					logDiffs.PushHeaderDiff(diff.Expected, diff.Actual, header, headerNoise)
				} else if strings.HasPrefix(path, "body.") {
					bodyPart := strings.TrimPrefix(path, "body.")
					switch bodyPart {
					case "message_length":
						// Message length is a good indicator of difference for gRPC
						logDiffs.PushHeaderDiff(diff.Expected, diff.Actual, "message_length (body)", bodyNoise)
					case "compression_flag":
						// Compression flag
						logDiffs.PushHeaderDiff(diff.Expected, diff.Actual, "compression_flag (body)", bodyNoise)
					case "decoded_data":
						// Handle decoded data differences - could be JSON or canonical format
						if jsonComparisonResult.Matches() {
							logDiffs.SetHasarrayIndexMismatch(true)
							logDiffs.PushFooterDiff(strings.Join(jsonComparisonResult.Differences(), ", "))
						}
						if diff.Message == reorderedRepeatedMessage {
							// Only the order of a repeated field differs: say so.
							logDiffs.PushFooterDiff(reorderedRepeatedMessage)
						}
						logDiffs.PushBodyDiff(diff.Expected, diff.Actual, bodyNoise)
					default:
						// Any other body differences
						logDiffs.PushBodyDiff(diff.Expected, diff.Actual, bodyNoise)
					}
				} else if isMetadataDiffKey(path) {
					// A custom trailer, or grpc-message.
					logDiffs.PushHeaderDiff(diff.Expected, diff.Actual, path, headerNoise)
				} else if strings.HasPrefix(path, "trailers.") {
					// a test that fails on its
					// grpc-status alone shows it, not an empty diff.
					logDiffs.PushHeaderDiff(diff.Expected, diff.Actual, path, nil)
				}
			}
		} else {
			// If there are no specific differences but match still failed, show a generic message
			logDiffs.PushHeaderDiff("See logs for details", "Matching failed", "gRPC", nil)
		}

		// Print the differences
		if emitFailureLogs {
			for _, why := range patternWhys {
				logger.Warn("a noise pattern does not excuse a field", zap.String("testCase", tc.Name), zap.String("reason", why))
			}
			_, err := newLogger.Printf(logs)
			if err != nil {
				utils.LogError(logger, err, "failed to print the logs")
			}

			err = logDiffs.Render()
			if err != nil {
				utils.LogError(logger, err, "failed to render the diffs")
			}
		}
	} else if !mo.noPassLine {
		// Display success message
		newLogger := pp.New()
		newLogger.SetOutput(mo.out())
		newLogger.WithLineInfo = false
		newLogger.SetColorScheme(models.GetPassingColorScheme())
		var log2 = ""
		log2 += newLogger.Sprintf("Testrun passed for testcase with id: %s\n\n--------------------------------------------------------------------\n\n", tc.Name)
		_, err := newLogger.Printf(log2)
		if err != nil {
			utils.LogError(logger, err, "failed to print the logs")
		}
	}

	var bodyAssessment *models.FailureAssessment
	if !decodedDataNormal {
		// Every message whose difference stands is graded, the worst
		// kept, so a stream's later message that broke the schema is not
		// hidden behind a first that changed a value.
		var assessed []*models.FailureAssessment
		for i, m := range standing {
			assess, cats := gradeMessageBody(m[0], m[1], reorderedOnly, mo.decode, bodyNoise, ignoreOrdering)
			currentCategories = append(currentCategories, cats...)
			if assess == nil {
				currentRisk = models.High
				if len(standing) > 1 {
					// Said in the stream's assessment, which must not read
					// as better than the result it belongs to.
					assessed = append(assessed, &models.FailureAssessment{Risk: models.High, Category: cats,
						Reasons: []string{fmt.Sprintf("Message %d could not be read field by field.", i+1)}})
				}
				continue
			}
			currentRisk = matcher.MaxRisk(currentRisk, assess.Risk)
			assessed = append(assessed, assess)
		}
		// A lone message no reading graded has no assessment, as before.
		if len(assessed) > 0 {
			bodyAssessment = mergeAssessments(assessed)
		}
	}

	// A compression flag that stands, nothing else grading the body, is a
	// changed value under an unchanged schema.
	if compressionStands && len(currentCategories) == 0 {
		currentRisk = matcher.MaxRisk(currentRisk, models.Medium)
		currentCategories = append(currentCategories, models.SchemaUnchanged)
	}

	// A field a pattern kept is a changed value, graded at least Medium as
	// the HTTP matcher grades a header or a body value a pattern keeps, so
	// the failure and its reason reach the report (replay keeps a failed
	// test's assessment only with a risk). A header is a changed header; a
	// body field the comparison did not grade itself (a compression flag)
	// is a changed value under an unchanged schema.
	if len(patternWhys) > 0 {
		currentRisk = matcher.MaxRisk(currentRisk, models.Medium)
		if keptField && len(currentCategories) == 0 {
			currentCategories = append(currentCategories, models.SchemaUnchanged)
		}
		if keptHeader {
			currentCategories = append(currentCategories, models.HeaderChanged)
		}
	}

	// remove duplicates
	catMap := make(map[models.FailureCategory]bool)
	uniqueCategories := []models.FailureCategory{}
	for _, cat := range currentCategories {
		if !catMap[cat] {
			catMap[cat] = true
			uniqueCategories = append(uniqueCategories, cat)
		}
	}
	uniqueCategories = worstSchemaCategory(uniqueCategories)

	// Why a field a pattern-guarded entry names is compared is kept with the
	// result, so the report says it, not only the console.
	if len(patternWhys) > 0 {
		if bodyAssessment == nil {
			bodyAssessment = &models.FailureAssessment{Category: uniqueCategories, Risk: currentRisk}
		}
		bodyAssessment.Reasons = append(bodyAssessment.Reasons, patternWhys...)
	}

	result.FailureInfo = models.FailureInfo{
		Risk:       currentRisk,
		Category:   uniqueCategories,
		Assessment: bodyAssessment,
	}

	return matched, result
}

// PrintPassLine prints the line a passing gRPC test case gets, to out (none
// when out is nil, as WithConsole's): for a caller that decides the pass
// itself (the replay's additive auto-pass).
func PrintPassLine(tc *models.TestCase, logger *zap.Logger, out io.Writer) {
	printPassLine(tc, logger, matchOptions{console: out}.out())
}

func printPassLine(tc *models.TestCase, logger *zap.Logger, out io.Writer) {
	newLogger := pp.New()
	newLogger.SetOutput(out)
	newLogger.WithLineInfo = false
	newLogger.SetColorScheme(models.GetPassingColorScheme())
	if _, err := newLogger.Printf("Testrun passed for testcase with id: %s\n\n--------------------------------------------------------------------\n\n", tc.Name); err != nil {
		utils.LogError(logger, err, "failed to print the logs")
	}
}

func printFailLine(tc *models.TestCase, logger *zap.Logger, out io.Writer) {
	newLogger := pp.New()
	newLogger.SetOutput(out)
	newLogger.WithLineInfo = false
	newLogger.SetColorScheme(models.GetFailingColorScheme())
	if _, err := newLogger.Printf("Testrun failed for testcase with id: %s\n\n--------------------------------------------------------------------\n\n", tc.Name); err != nil {
		utils.LogError(logger, err, "failed to print the logs")
	}
}

// ParseGrpcStatus parses a grpc-status trailer value to int. An empty string
// (trailer absent) is treated as 0 (OK).
func parseGrpcStatus(s string) int {
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		// Non-numeric grpc-status trailer — treat as unknown error so it
		// causes a mismatch rather than silently passing as OK (0).
		return -1
	}
	return n
}

// provenGrpcStatusMatch reports, whether two
// grpc-status trailer values say the same status. Two codes compare as codes.
// A value that is no code, absent or not a number, matches only the same
// value: an answer without grpc-status is not an OK one. A gRPC client reads
// it as an error (grpc-go: UNKNOWN), and a recording that lacks it may have
// lost it, as keploy's recorder did before v3.6.148 for trailers split across
// CONTINUATION frames (the call's headers were kept as its trailers), so its
// status is not known. Read as 0, a failed call recorded so passed against an
// app that now answers OK.
//
// It is not read as UNKNOWN either: keploy's replay client reads the app's
// answer through grpc-go, which says UNKNOWN for an answer without
// grpc-status and for one with grpc-status 2 alike, so an answer recorded
// without its status would pass against an app that now fails UNKNOWN.
//
// Two absent values match: the comparison of an answer whose trailers are
// the recording's own (a stream the app held open, the start of an answer
// that stalled) is not failed by them.
func provenGrpcStatusMatch(expected, actual string) bool {
	e, eErr := strconv.Atoi(expected)
	a, aErr := strconv.Atoi(actual)
	if eErr == nil && aErr == nil {
		return e == a
	}
	return expected == actual
}

// provenGrpcStatusCode is a grpc-status value as the result holds it under
// exact serving: -1 for one that is no code, absent too, never 0.
func provenGrpcStatusCode(s string) int {
	if s == "" {
		return -1
	}
	return parseGrpcStatus(s)
}

// shownGrpcStatus is a grpc-status value as a difference shows it under the
// exact serving: as written, "none" when absent.
func shownGrpcStatus(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// grpcDiff is one entry in the differences map. It was an anonymous struct
// literal repeated at every site; naming it is what lets the per-message
// comparison live in its own function.
type grpcDiff struct {
	Expected string
	Actual   string
	Message  string
	// missing: the answer lacks the field the recording holds. Only a noise
	// entry with no patterns excuses it: a pattern holds a value.
	missing bool
	// number: the field's values are numbers, which a reason names by
	// their digits, not as text.
	number bool
	// held are the recorded and the live value a noise entry's patterns
	// hold the field to where Expected and Actual are not those values:
	// decoded data, which a difference shows canonicalized, is held as
	// recorded and as answered.
	held *[2]string
}

// grpcNoiseEntry is the noise entry that names the field at a difference's
// path, the name a reason gives that field, and whether an entry names it.
func grpcNoiseEntry(path string, bodyNoise, headerNoise map[string][]string) (string, []string, bool) {
	pathParts := strings.Split(path, ".")
	if len(pathParts) < 2 {
		return "", nil, false
	}
	switch pathParts[0] {
	case "body":
		// Strip a per-message index before the lookup. A user's
		// assertions.noise holds bare `decoded_data` / `message_length` /
		// `compression_flag`; joining a streaming key's parts would ask for
		// `1.decoded_data`, match nothing, and silently render every
		// recorded gRPC noise entry inert — so previously-suppressed
		// flakiness would reappear as failures with no diagnostic, since
		// this matcher never calls WarnUnmatchableBodyNoise.
		fields := pathParts[1:]
		if len(fields) > 1 && isAllDigits(fields[0]) {
			fields = fields[1:]
		}
		pats, found := bodyNoise[strings.Join(fields, ".")]
		return path, pats, found
	case "headers", "trailers":
		// A trailer is metadata as a header is: one noise entry,
		// header.<name>, excuses the name in either block. (grpc-status is
		// compared after noise is applied, so no entry reaches it.)
		// Resolved as the HTTP matcher resolves a header's entry
		// (CompareHeaders: matcher.SubstringKeyMatch), so one global header
		// entry names the same headers on an HTTP and a gRPC answer.
		name, ok := grpcMetadataName(path)
		if !ok {
			return "", nil, false
		}
		pats, found := matcher.SubstringKeyMatch(name, headerNoise)
		if !found {
			// The whole-section entry (noise header: [] or "*") excuses every
			// header, as the HTTP matcher's does.
			if _, all := headerNoise["header"]; all {
				return "header." + name, nil, true
			}
		}
		return "header." + name, pats, found
	}
	return "", nil, false
}

// grpcMetadataName extracts the full metadata key name from a gRPC difference
// path by stripping its exact block prefix rather than taking the last dot
// segment, so dotted metadata names are preserved intact.
func grpcMetadataName(path string) (string, bool) {
	switch {
	case strings.HasPrefix(path, "headers.ordinary_headers."):
		name := strings.TrimPrefix(path, "headers.ordinary_headers.")
		return name, name != ""
	case strings.HasPrefix(path, "headers.pseudo_headers."):
		name := strings.TrimPrefix(path, "headers.pseudo_headers.")
		return name, name != ""
	case strings.HasPrefix(path, "trailers."):
		name := strings.TrimPrefix(path, "trailers.")
		return name, name != ""
	case strings.HasPrefix(path, "headers."):
		name := strings.TrimPrefix(path, "headers.")
		return name, name != ""
	default:
		return "", false
	}
}

// grpcPatternWhy is why a noise entry with patterns does not excuse the
// difference d at field: the answer lacks the field, or its live value, or
// else its recorded one, is outside the patterns. It is "" where the entry
// excuses the difference: it has no patterns, or each value matches one.
func grpcPatternWhy(field string, pats []string, d grpcDiff) string {
	if len(pats) == 0 {
		return ""
	}
	if d.missing {
		return matcher.ResponsePatternWhy(field, pats, "live", "absent")
	}
	recorded, live := d.Expected, d.Actual
	if d.held != nil {
		recorded, live = d.held[0], d.held[1]
	}
	if ok, _ := matcher.MatchesAnyRegex(live, pats); !ok {
		return matcher.ResponsePatternWhy(field, pats, "live", grpcShape(live, d.number))
	}
	if ok, _ := matcher.MatchesAnyRegex(recorded, pats); !ok {
		return matcher.ResponsePatternWhy(field, pats, "recorded", grpcShape(recorded, d.number))
	}
	return ""
}

// grpcShape names a value by its kind and length, never its text: a value a
// noise pattern guards may be a secret.
func grpcShape(v string, number bool) string {
	if number {
		return matcher.NumberShape(len(v))
	}
	return matcher.StringShape(len(v))
}

// msgComparison reports how one length-prefixed message compared.
type msgComparison struct {
	decodedNormal bool
	expected      string
	actual        string
	json          matcher.JSONComparisonResult
	// reorderedOnly: the decoded data differs only in the order of a
	// repeated field's elements (protoscope, with order kept).
	reorderedOnly bool
	// rows: the BodyResult row of each of this message's difference keys,
	// so noise that excuses a key marks its row matched.
	rows map[string]int // dataKey and lengthKey: this message's decoded_data and message_length
	// difference keys.
	dataKey, lengthKey string
}

// isAllDigits reports whether s is a non-empty run of ASCII digits, i.e. a
// message index in a difference key like `body.1.decoded_data`.
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// compareGrpcMessage compares ONE length-prefixed message and records its
// differences and BodyResult entries.
//
// This is the body-comparison logic that used to be inline against
// GrpcResp.Body, unchanged in substance — the same compression-flag, length
// and decoded-data checks, the same JSON-versus-canonicalization split, and
// the same rule that a length difference is forgiven when the decoded data is
// identical. What is new is that it runs once per message and that its
// difference keys can carry the message index.
//
// The key shape is deliberate. With a single message on both sides the keys
// are exactly what they have always been (`body.decoded_data`), so existing
// noise entries, reports and UI keep working untouched. Only a real stream
// produces `body.<n>.decoded_data`.
func compareGrpcMessage(
	msgIdx int,
	indexed bool,
	expMsg, actMsg models.GrpcLengthPrefixedMessage,
	differences map[string]grpcDiff,
	result *models.Result,
	bodyNoise map[string][]string,
	expRef time.Time,
	ignoreOrdering bool,
	ord canonOrder,
	warnOnce func(key string) bool,
	logger *zap.Logger,
) msgComparison {
	key := func(field string) string {
		if !indexed {
			return "body." + field
		}
		return fmt.Sprintf("body.%d.%s", msgIdx, field)
	}

	rows := map[string]int{}

	// Compare compression flag
	compressionFlagNormal := expMsg.CompressionFlag == actMsg.CompressionFlag
	if !compressionFlagNormal {
		differences[key("compression_flag")] = grpcDiff{
			Expected: fmt.Sprintf("%d", expMsg.CompressionFlag),
			Actual:   fmt.Sprintf("%d", actMsg.CompressionFlag),
			Message:  "compression flag mismatch",
			number:   true,
		}
	}
	rows[key("compression_flag")] = len(result.BodyResult)
	result.BodyResult = append(result.BodyResult, models.BodyResult{
		Normal:   compressionFlagNormal,
		Type:     models.GrpcCompression,
		Expected: fmt.Sprintf("%d", expMsg.CompressionFlag),
		Actual:   fmt.Sprintf("%d", actMsg.CompressionFlag),
	})

	// Compare message length
	messageLengthNormal := expMsg.MessageLength == actMsg.MessageLength
	if !messageLengthNormal {
		differences[key("message_length")] = grpcDiff{
			Expected: fmt.Sprintf("%d", expMsg.MessageLength),
			Actual:   fmt.Sprintf("%d", actMsg.MessageLength),
			Message:  "message length mismatch",
			number:   true,
		}
	}
	lengthResultIdx := len(result.BodyResult)
	rows[key("message_length")] = lengthResultIdx
	result.BodyResult = append(result.BodyResult, models.BodyResult{
		Normal:   messageLengthNormal,
		Type:     models.GrpcLength,
		Expected: fmt.Sprintf("%d", expMsg.MessageLength),
		Actual:   fmt.Sprintf("%d", actMsg.MessageLength),
	})

	// Compare decoded data — JSON comparison when both sides are valid JSON,
	// canonicalization otherwise.
	var decodedDataNormal bool
	decodedMessage := "decoded data mismatch"
	expectedDecodedData := expMsg.DecodedData
	actualDecodedData := actMsg.DecodedData
	var jsonComparisonResult matcher.JSONComparisonResult

	// Read once each, in place: []byte(s) copied the whole message for each
	// of the four reads (here and in the Debug line below, whose arguments
	// are built whether or not it logs).
	expIsJSON, actIsJSON := variables.IsJSONDoc(expectedDecodedData), variables.IsJSONDoc(actualDecodedData)
	if expIsJSON && actIsJSON {
		// Their sizes, never the messages: they are the recorded and the
		// app's answers.
		logger.Debug("Both gRPC decoded data are valid JSON, using JSON comparison",
			zap.Int("message_index", msgIdx),
			zap.Int("expected_bytes", len(expectedDecodedData)),
			zap.Int("actual_bytes", len(actualDecodedData)))

		expectedDecodedData = matcher.NormalizeNestedJSONForNoise(expectedDecodedData, bodyNoise, logger)
		actualDecodedData = matcher.NormalizeNestedJSONForNoise(actualDecodedData, bodyNoise, logger)

		validatedJSON, err := matcher.ValidateAndMarshalJSON(logger, &expectedDecodedData, &actualDecodedData)
		if err != nil {
			logger.Error("Failed to validate and marshal JSON for gRPC decoded data", zap.Error(err))
			decodedDataNormal = false
		} else if validatedJSON.IsIdentical() {
			jsonComparisonResult, err = matcher.JSONDiffWithNoiseControl(validatedJSON, bodyNoise, ignoreOrdering, logger)
			decodedDataNormal = jsonComparisonResult.IsExact()
			if err != nil {
				logger.Error("Failed to perform JSON diff with noise control", zap.Error(err))
				decodedDataNormal = false
			} else if !decodedDataNormal {
				if augNoise := addUnlearnedMessageTimeNoise(expMsg.DecodedData, actMsg.DecodedData, expRef, bodyNoise, ignoreOrdering); len(augNoise) > len(bodyNoise) {
					jsonComparisonResult, err = matcher.JSONDiffWithNoiseControl(validatedJSON, augNoise, ignoreOrdering, logger)
					decodedDataNormal = jsonComparisonResult.IsExact()
					if err != nil {
						logger.Error("Failed to perform JSON diff with noise control", zap.Error(err))
						decodedDataNormal = false
					}
				}
			}
		} else {
			logger.Debug("JSON structures are not identical, marking as mismatch")
			decodedDataNormal = false
		}
	} else {
		logger.Debug("At least one gRPC decoded data is not valid JSON, using canonicalization",
			zap.Int("message_index", msgIdx),
			zap.Bool("expectedIsJSON", expIsJSON),
			zap.Bool("actualIsJSON", actIsJSON))

		// Per-message only. Canonicalizing a whole stream would sort across
		// message boundaries and let a reordered stream match.
		//
		// Noise first: a field named by its field-number path (body:
		// ["8.2.1"]) is taken out of both sides, so a timestamp or a
		// generated id can be denoised without proto files -- the only way an
		// in-cluster replay, which has none, ever can.
		//
		// Then order, as the user configured it (ignoreOrdering, already
		// resolved: exact serving always keeps it): different fields
		// compare in any order, a repeated field's elements in order unless
		// order is ignored. A reorder alone is then said as one.
		keepOrder := !ignoreOrdering
		var invalid []string
		if expectedDecodedData == actualDecodedData {
			// The same text strips alike: once, one string for both.
			expectedDecodedData, invalid = stripProtoscopeNoise(expectedDecodedData, bodyNoise)
			actualDecodedData = expectedDecodedData
		} else {
			expectedDecodedData, invalid = stripProtoscopeNoise(expectedDecodedData, bodyNoise)
			actualDecodedData, _ = stripProtoscopeNoise(actualDecodedData, bodyNoise)
		}
		if warnOnce == nil {
			warnOnce = firstInvalidNoiseWarning
		}
		if len(invalid) > 0 && msgIdx == 0 && warnOnce("invalid-noise\x00"+strings.Join(invalid, "\x00")) {
			logger.Warn("these gRPC body noise entries have a pattern that does not compile, so they ignore nothing; fix the pattern",
				zap.Strings("noise", invalid))
		}
		var expCanon, actCanon string
		if expectedDecodedData == actualDecodedData {
			// Equal texts canonicalize to equal texts (canonicalizePair
			// is a function of its two inputs): once, and the row's two
			// sides share the one string, so a passing message holds one
			// canonical copy, not two.
			expCanon = canonicalizeSame(expectedDecodedData, keepOrder, ord)
			actCanon = expCanon
		} else {
			expCanon, actCanon = canonicalizePair(expectedDecodedData, actualDecodedData, keepOrder, ord)
		}
		decodedDataNormal = expCanon == actCanon
		if !decodedDataNormal {
			if augNoise := addUnlearnedMessageTimeNoise(expMsg.DecodedData, actMsg.DecodedData, expRef, bodyNoise, ignoreOrdering); len(augNoise) > len(bodyNoise) {
				expStripped, _ := stripProtoscopeNoise(expMsg.DecodedData, augNoise)
				actStripped, _ := stripProtoscopeNoise(actMsg.DecodedData, augNoise)
				expCanonAug, actCanonAug := canonicalizePair(expStripped, actStripped, keepOrder, ord)
				if expCanonAug == actCanonAug {
					expCanon, actCanon = expCanonAug, actCanonAug
					decodedDataNormal = true
				}
			}
		}
		if !decodedDataNormal && keepOrder && CanonicalizeTopLevelBlocks(expectedDecodedData) == CanonicalizeTopLevelBlocks(actualDecodedData) {
			decodedMessage = reorderedRepeatedMessage
		}
		expectedDecodedData = expCanon
		actualDecodedData = actCanon
	}

	if !decodedDataNormal {
		differences[key("decoded_data")] = grpcDiff{
			Expected: expectedDecodedData,
			Actual:   actualDecodedData,
			Message:  decodedMessage,
			held:     &[2]string{expMsg.DecodedData, actMsg.DecodedData},
		}
	}
	rows[key("decoded_data")] = len(result.BodyResult)
	result.BodyResult = append(result.BodyResult, models.BodyResult{
		Normal:   decodedDataNormal,
		Type:     models.GrpcData,
		Expected: expectedDecodedData,
		Actual:   actualDecodedData,
	})

	// A length difference is forgiven when the decoded data is identical —
	// mocks can be hand-edited, and CreatePayloadFromLengthPrefixedMessage
	// deliberately re-derives the length from the re-encoded payload. Scoped
	// to THIS message's length result, not the first one in the slice.
	if decodedDataNormal && !messageLengthNormal {
		logger.Debug("Ignoring message length mismatch since decoded data is identical",
			zap.Int("message_index", msgIdx),
			zap.Uint32("expected", expMsg.MessageLength),
			zap.Uint32("actual", actMsg.MessageLength))
		result.BodyResult[lengthResultIdx].Normal = true
		delete(differences, key("message_length"))
	}

	return msgComparison{
		decodedNormal: decodedDataNormal,
		expected:      expectedDecodedData,
		actual:        actualDecodedData,
		json:          jsonComparisonResult,
		reorderedOnly: decodedMessage == reorderedRepeatedMessage,
		rows:          rows,
		dataKey:       key("decoded_data"),
		lengthKey:     key("message_length"),
	}
}

// schemaScale orders the schema categories from least to most severe: a
// response's schema is unchanged, added to, or broken -- one of them.
var schemaScale = []models.FailureCategory{models.SchemaUnchanged, models.SchemaAdded, models.SchemaBroken}

// worstSchemaCategory keeps the most severe schema category of cats and
// every other category as it is: a stream short of a message (broken)
// whose first standing message only changed a value (unchanged) is a broken
// schema, never both.
func worstSchemaCategory(cats []models.FailureCategory) []models.FailureCategory {
	worst := -1
	for _, c := range cats {
		for i, sc := range schemaScale {
			if c == sc && i > worst {
				worst = i
			}
		}
	}
	if worst < 0 {
		return cats
	}
	out := cats[:0:0]
	for _, c := range cats {
		keep := true
		for i, sc := range schemaScale {
			if c == sc && i != worst {
				keep = false
			}
		}
		if keep {
			out = append(out, c)
		}
	}
	return out
}

// gradeMessageBody grades one message's standing body difference: read with
// a schema (decode, WithAssessmentDecoder) or as JSON, as a JSON difference
// is; a reorder alone (reorderedOnly, every standing message's) as one;
// protoscope no schema read, field by field (protoscopeAssessment). A nil
// assessment is a High failure, its categories the reason: a broken schema
// for a body with no field-by-field reading, an internal failure for JSON
// that could not be graded.
func gradeMessageBody(exp, act string, reorderedOnly bool, decode func(expected, actual string) (string, string, bool),
	bodyNoise map[string][]string, ignoreOrdering bool) (*models.FailureAssessment, []models.FailureCategory) {
	// A reorder alone keeps its own grading and reason below: decoded, it
	// would read as a value change. A body holding a noise mark (a value its
	// pattern allowed, stripNoisyBlocks) is not decoded: the schema would read
	// the mark as the field's value (a 0, or a field of the wrong wire type),
	// so it is graded by field number below, where the mark is what it is.
	marked := strings.Contains(exp, noiseMark) || strings.Contains(act, noiseMark)
	if decode != nil && !reorderedOnly && !marked && (!variables.IsJSONDoc(exp) || !variables.IsJSONDoc(act)) {
		if e, a, ok := decode(exp, act); ok {
			exp, act = e, a
		}
	}
	if variables.IsJSONDoc(exp) && variables.IsJSONDoc(act) {
		assess, err := matcher.ComputeFailureAssessmentJSON(exp, act, bodyNoise, ignoreOrdering)
		if err != nil || assess == nil {
			return nil, []models.FailureCategory{models.InternalFailure}
		}
		if assess.Risk == models.None {
			// The same fields and values, read with the schema, yet the
			// bytes the comparison read differ: an encoding difference
			// (field order in a list, packed or unpacked, a default written
			// explicitly). It fails the test, so it is graded.
			assess.Risk = models.Medium
			if len(assess.Category) == 0 {
				assess.Category = []models.FailureCategory{models.SchemaUnchanged}
			}
			assess.Reasons = append(assess.Reasons, encodingOnlyReason)
		}
		return assess, assess.Category
	}
	if reorderedOnly {
		// Only a repeated field's order differs (protoscope, with order
		// kept: test.ignoreOrdering off or exact serving): the schema
		// and the values are the recorded ones, as a reordered JSON array
		// is graded. The reason, with how a map is compared as a map (the
		// service's protos), is persisted with the result, so the report
		// and JUnit say it, not only the console.
		return &models.FailureAssessment{
			Category: []models.FailureCategory{models.SchemaUnchanged},
			Risk:     models.Medium,
			Reasons:  []string{reorderedRepeatedMessage},
		}, []models.FailureCategory{models.SchemaUnchanged}
	}
	// No schema read the bodies: their protoscope is graded field by field,
	// by number and wire type, so a changed value is not taken for a broken
	// schema.
	if assess, ok := protoscopeAssessment(exp, act); ok {
		return assess, assess.Category
	}
	// A body with no field-by-field reading → Broken
	return nil, []models.FailureCategory{models.SchemaBroken}
}

// encodingOnlyReason: the bodies, read with the schema, carry the same
// fields and values; the comparison of the recorded bytes saw them differ.
const encodingOnlyReason = "the decoded fields are equal: the bodies differ only in how they are encoded"

// useIndexedKeys reports whether difference keys should carry a message
// index.
//
// They must NOT while both sides carry a single message. Every recording made
// before streams were representable is unary, users' assertions.noise holds
// the bare string `body.decoded_data`, and the report reader and UI key off
// these names. Indexing unconditionally would rename every unary failure —
// invisibly, because the noise lookup strips the index and would keep
// suppressing correctly either way.
func useIndexedKeys(expMsgs, actMsgs []models.GrpcLengthPrefixedMessage) bool {
	return len(expMsgs) > 1 || len(actMsgs) > 1
}

// reorderedRepeatedMessage says a gRPC message's decoded data differs only in
// the order of a repeated field's elements, which are compared in order when
// order is kept (test.ignoreOrdering off). Protoscope
// text carries no schema, so a map field's entries are compared in order too,
// unless the run's protos (local or uploaded for the release) name the field
// a map (WithUnorderedFields).
const reorderedRepeatedMessage = "decoded data mismatch: a repeated field's elements came back in another order (test.ignoreOrdering is off, so repeated fields are compared in order); a map field is compared in any order when the run has the service's protos (--proto-file or --proto-dir, or uploaded for the release), which say which fields are maps"

// invalidNoiseWarned remembers which invalid gRPC noise entries were already
// reported, so a global entry is said once, not on every test case.
var invalidNoiseWarned sync.Map

func firstInvalidNoiseWarning(key string) bool {
	_, seen := invalidNoiseWarned.LoadOrStore(key, true)
	return !seen
}

func isProtectedGRPCMetadataPath(path string) bool {
	switch {
	case strings.HasPrefix(path, "headers.ordinary_headers."):
		return models.IsProtectedHeader(strings.TrimPrefix(path, "headers.ordinary_headers."))
	case strings.HasPrefix(path, "headers.pseudo_headers."):
		return models.IsProtectedHeader(strings.TrimPrefix(path, "headers.pseudo_headers."))
	case strings.HasPrefix(path, "trailers."):
		return models.IsProtectedHeader(strings.TrimPrefix(path, "trailers."))
	default:
		return false
	}
}

func isProtectedGRPCEnvNoiseField(field string) bool {
	lower := strings.ToLower(strings.TrimSpace(field))
	for _, prefix := range []string{"header.", "trailer."} {
		if name, ok := strings.CutPrefix(lower, prefix); ok {
			return models.IsProtectedHeader(name)
		}
	}
	for _, prefix := range []string{"header[", "trailer["} {
		if rest, ok := strings.CutPrefix(lower, prefix); ok {
			if name, ok := strings.CutSuffix(rest, "]"); ok {
				return models.IsProtectedHeader(name)
			}
		}
	}
	return false
}

type protectedGRPCHeaderSnapshot struct {
	order []string
	rows  map[string]models.HeaderResult
}

func cloneGRPCHeaderResult(hr models.HeaderResult) models.HeaderResult {
	out := hr
	if hr.Expected.Value != nil {
		out.Expected.Value = append([]string(nil), hr.Expected.Value...)
	}
	if hr.Actual.Value != nil {
		out.Actual.Value = append([]string(nil), hr.Actual.Value...)
	}
	return out
}

func grpcHeaderResultKeyLower(hr models.HeaderResult) string {
	key := hr.Expected.Key
	if key == "" {
		key = hr.Actual.Key
	}
	return strings.ToLower(strings.TrimSpace(key))
}

func snapshotProtectedGRPCHeaderRows(rows []models.HeaderResult) protectedGRPCHeaderSnapshot {
	var snap protectedGRPCHeaderSnapshot
	for _, hr := range rows {
		lk := grpcHeaderResultKeyLower(hr)
		if lk == "" || !models.IsProtectedHeader(lk) {
			continue
		}
		if snap.rows == nil {
			snap.rows = make(map[string]models.HeaderResult)
		}
		if existing, exists := snap.rows[lk]; !exists {
			snap.order = append(snap.order, lk)
			snap.rows[lk] = cloneGRPCHeaderResult(hr)
		} else if existing.Normal && !hr.Normal {
			snap.rows[lk] = cloneGRPCHeaderResult(hr)
		}
	}
	return snap
}

func restoreProtectedGRPCHeaderRows(rows []models.HeaderResult, snap protectedGRPCHeaderSnapshot) []models.HeaderResult {
	if len(snap.rows) == 0 {
		return rows
	}
	seen := make(map[string]bool, len(snap.rows))
	for i := range rows {
		lk := grpcHeaderResultKeyLower(rows[i])
		if orig, ok := snap.rows[lk]; ok {
			rows[i] = cloneGRPCHeaderResult(orig)
			seen[lk] = true
		}
	}
	for _, lk := range snap.order {
		if !seen[lk] {
			rows = append(rows, cloneGRPCHeaderResult(snap.rows[lk]))
		}
	}
	return rows
}
