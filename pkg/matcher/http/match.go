// Package http for http matching
package http

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/k0kubun/pp/v3"
	"github.com/wI2L/jsondiff"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/envrewrite"
	matcherUtils "go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/matcher/protobuf"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
)

// Assignable global variables for system and utility functions
var jsonValid234 = json.Valid
var fmtSprint234 = fmt.Sprint
var ppNew234 = pp.New

// MatchOption tunes Match without changing its signature — enterprise and
// k8s-proxy both call Match, so a new parameter would break them on their next
// OSS bump.
type MatchOption func(*matchOptions)

type matchOptions struct {
	autoHeaderNoise bool
	// noPassLine: the caller failed the test case on its own (a template
	// variable's place), so a comparison that matches prints no pass line.
	noPassLine bool
	// recordedBody is the body the expected response's digest headers were
	// computed over, when that is not tc.HTTPResp.Body (see WithRecordedBody).
	recordedBody *string
	// console is where the comparison's lines go (WithConsole); nil, the
	// default, prints nothing.
	console io.Writer
	// envRewrites carries auto-replay admission-rewritten env var pairs
	// (WithEnvRewrites); nil outside auto-replay.
	envRewrites []models.EnvRewrite
	// absentResponseHeaders holds lowercased header keys that may be excused
	// when present in the recorded test response and ABSENT from the actual
	// live response (WithAbsentResponseHeaders).
	absentResponseHeaders map[string]struct{}
	// onAbsentResponseHeaderExcused, when non-nil, is called with the
	// lowercased header key each time absentResponseHeaders excuses a missing
	// response header.
	onAbsentResponseHeaderExcused func(key string)
}

// out is o's console, io.Discard for none.
func (o matchOptions) out() io.Writer {
	if o.console == nil {
		return io.Discard
	}
	return o.console
}

// WithConsole makes w the console the comparison writes its lines to: the
// "Testrun passed" and "Testrun failed" lines, and a failure's diff, which
// names the test case's expected and actual header values and bodies whole.
// With none, or a nil w, it prints nothing: a program that embeds keploy (a
// k8s proxy, whose stdout is its pod's log) must never have an answer's body
// written to a log. keploy's CLI gives its run's console (os.Stdout).
func WithConsole(w io.Writer) MatchOption {
	return func(o *matchOptions) { o.console = w }
}

// WithAutoHeaderNoise forgives a VALUE difference on response headers the server
// mints fresh on every call — the HTTP date, request/correlation ids and
// distributed-trace ids (models.IsVolatileResponseHeader).
//
// Presence is still asserted: a header that only one side carries stays a
// failure. Off unless the caller asks.
func WithAutoHeaderNoise(enabled bool) MatchOption {
	return func(o *matchOptions) { o.autoHeaderNoise = enabled }
}

// WithoutPassLine says the caller has already failed the test case on its
// own (a template variable's place the answer does not satisfy): a
// comparison that matches then prints no "Testrun passed" line for it. A
// difference is printed as before.
func WithoutPassLine() MatchOption {
	return func(o *matchOptions) { o.noPassLine = true }
}

// PrintPassLine prints the "Testrun passed" line for tc, as Match prints it
// for a comparison that passes when it emits its logs, unless opts say the
// caller failed the test case on its own (WithoutPassLine). For a caller
// that compared quietly first (emitFailureLogs false) and found it passing.
func PrintPassLine(tc *models.TestCase, logger *zap.Logger, opts ...MatchOption) {
	var mo matchOptions
	for _, o := range opts {
		o(&mo)
	}
	if mo.noPassLine {
		return
	}
	newLogger := ppNew234()
	newLogger.SetOutput(mo.out())
	newLogger.WithLineInfo = false
	newLogger.SetColorScheme(models.GetPassingColorScheme())
	var log2 = ""
	log2 += newLogger.Sprintf("Testrun passed for testcase with id: %s\n\n--------------------------------------------------------------------\n\n", tc.Name)
	if _, err := newLogger.Printf(log2); err != nil {
		utils.LogError(logger, err, "failed to print the logs")
	}
}

// WithEnvRewrites supplies admission-rewritten environment variable pairs for
// auto-replay response matching via the enterprise envrewrite hook. Never set
// outside auto-replay.
func WithEnvRewrites(rewrites []models.EnvRewrite) MatchOption {
	return func(o *matchOptions) {
		if len(rewrites) > 0 {
			o.envRewrites = rewrites
		}
	}
}

// WithRecordedBody says the expected body was resolved from a test case's
// placeholders for this run (pkg/templates), and what the body was when it was
// recorded: each placeholder at its config.yaml value. When this run's values
// made the expected body differ from that, a header that is a digest of the
// recorded body (an Express, Rails, Spring or hex ETag, Content-MD5, Digest;
// bodydigest.Form lists them) is asserted as the same digest of the answer's
// body, recomputed; any other value of such a header (a resource version) is
// compared as written. Content-Length already follows the body.
func WithRecordedBody(body string) MatchOption {
	return func(o *matchOptions) { o.recordedBody = &body }
}

// WithAbsentResponseHeaders forgives a recorded test-response header that is
// ABSENT from the actual live response (inRec && !inLive) when its lowercased
// key is in keys and not on the canonical protect list (models.IsProtectedHeader).
// It NEVER excuses a protected header, a header present in live with a different
// value, or an extra header absent from the recording. When onExcused is
// non-nil, it is called with each lowercased key actually excused.
func WithAbsentResponseHeaders(keys map[string]struct{}, onExcused func(key string)) MatchOption {
	return func(o *matchOptions) {
		if len(keys) == 0 {
			return
		}
		norm := make(map[string]struct{}, len(keys))
		for k := range keys {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk != "" && !models.IsProtectedHeader(lk) {
				norm[lk] = struct{}{}
			}
		}
		if len(norm) == 0 {
			return
		}
		o.absentResponseHeaders = norm
		o.onAbsentResponseHeaderExcused = onExcused
	}
}

// Match compares the app's answer with the test case's expected response, as
// written: nothing in tc is matched by its value against anything else.
func Match(tc *models.TestCase, actualResponse *models.HTTPResp, noiseConfig map[string]map[string][]string, ignoreOrdering bool, compareAll bool, logger *zap.Logger, emitFailureLogs bool, opts ...MatchOption) (bool, *models.Result) {
	var mo matchOptions
	for _, opt := range opts {
		opt(&mo)
	}
	// Under the proven switch response arrays are compared in order.
	ignoreOrdering = matcherUtils.ResponseIgnoreOrdering(ignoreOrdering)
	// If the response body was skipped during recording (>1MB), compute body size comparison
	// and clear the actual body so the normal comparison runs (empty vs empty).
	// receivedBody is the body as it came, which the test case's assertions,
	// when they judge it, read (below).
	var bodySizeResult models.IntResult
	receivedBody := actualResponse.Body
	if tc.HTTPResp.BodySkipped {
		actualBodySize := int64(len(actualResponse.EffectiveBodyBytes()))
		bodySizeMatch := tc.HTTPResp.BodySize == actualBodySize

		// Said only by a comparison that emits its logs and judges by the
		// size: assertions that judge in its place do not read it.
		if emitFailureLogs && !AssertionsReplaceComparison(tc) {
			logger.Info("response body was greater than 1MB during recording, comparing body size",
				zap.String("testcase", tc.Name),
				zap.Int64("expected_size", tc.HTTPResp.BodySize),
				zap.Int64("actual_size", actualBodySize),
				zap.Bool("size_match", bodySizeMatch))
		}

		// Its size, never the body: it is the app's answer, a token or a
		// user's data among it.
		logger.Debug("actual response body (skipped during recording)",
			zap.String("testcase", tc.Name),
			zap.Int64("body_bytes", actualBodySize))

		bodySizeResult = models.IntResult{
			Normal:   bodySizeMatch,
			Expected: int(tc.HTTPResp.BodySize),
			Actual:   int(actualBodySize),
		}

		// Clear actual body so body comparison below runs as empty vs empty
		actualResponse.Body = ""
		actualResponse.BodyRaw = nil
	}

	undecodedBody := tc.HTTPResp.BodyUndecoded || actualResponse.BodyUndecoded
	bodyType := models.Plain
	if undecodedBody {
		bodyType = models.Binary
	} else if jsonValid234([]byte(actualResponse.Body)) {
		bodyType = models.JSON
	}

	expDisplay := tc.HTTPResp.Body
	if tc.HTTPResp.BodyUndecoded {
		expDisplay = base64.StdEncoding.EncodeToString(tc.HTTPResp.BodyRaw)
	}
	actDisplay := actualResponse.Body
	if actualResponse.BodyUndecoded {
		actDisplay = base64.StdEncoding.EncodeToString(actualResponse.BodyRaw)
	}

	pass := true
	hRes := &[]models.HeaderResult{}
	res := &models.Result{
		StatusCode: models.IntResult{
			Normal:   false,
			Expected: tc.HTTPResp.StatusCode,
			Actual:   actualResponse.StatusCode,
		},
		BodyResult: []models.BodyResult{{
			Normal:   false,
			Type:     bodyType,
			Expected: expDisplay,
			Actual:   actDisplay,
		}},
		BodySizeResult: bodySizeResult,
	}

	// If body size comparison failed, mark pass as false
	if tc.HTTPResp.BodySkipped && !bodySizeResult.Normal {
		pass = false
	}

	noise := tc.Noise
	// Copy the shared config maps before merging this test case's noise into
	// them, otherwise each test case permanently widens the noise applied to
	// every later one.
	var (
		bodyNoise    = matcherUtils.CloneNoiseMap(noiseConfig["body"])
		headerNoise  = matcherUtils.CloneNoiseMap(noiseConfig["header"])
		wildcardBody bool
	)
	// wildcardBody carries this on its own. Writing the sentinel back into
	// tc.Noise used to be how it reached the body-skip check; that mutated the
	// caller's test case, panicked when tc.Noise was nil, and could be persisted
	// back to disk by a later re-encode.
	ignoreFields, hasWildcard := bodyNoise["*"]
	wildcardBody = hasWildcard && len(ignoreFields) > 0 && ignoreFields[0] == "*"

	tcBodyNoise, tcHeaderNoise, skipBody := matcherUtils.SplitNoise(noise, logger)
	// The global wildcard means "ignore every response body" on its own; it
	// must not depend on the test case also carrying a bare "body" key, which
	// stops being the skip sentinel once that key lists field paths.
	skipBody = skipBody || wildcardBody
	for field, regexArr := range tcBodyNoise {
		bodyNoise[field] = regexArr
	}
	for field, regexArr := range tcHeaderNoise {
		headerNoise[field] = regexArr
	}

	// stores the json body after removing the noise
	cleanExp, cleanAct := tc.HTTPResp.Body, actualResponse.Body

	// bodyActuallyCompared distinguishes "the body was compared and passed" from
	// "the body comparison never ran". `pass` starts true and SEVERAL paths below
	// leave it that way without looking at a single byte: a non-JSON body with
	// compareAll off, the skipBody sentinel, a wildcard noise entry, and the >1MB
	// BodySkipped path whose actual body is deliberately cleared. Only a body that
	// was really compared says anything about the bytes, and only that can justify
	// forgiving a digest computed FROM those bytes.
	bodyActuallyCompared := false

	// A body that is no JSON is compared byte for byte with --compare-all,
	// under the proven switch (every part of a response is compared there),
	// and whenever the recorded and the live body differ in kind: JSON
	// against no JSON, or an empty body against a non-empty one. Left
	// uncompared, a test that recorded {"n":7} passed on the app's 200 with
	// keploy's plain-text "no matching mock" in its place, or with no body at
	// all. Only a non-JSON body of the recorded kind, with the switch off and
	// no --compare-all, is still not compared, as before.
	expectedJSON := jsonValid234([]byte(tc.HTTPResp.Body))
	kindDiffers := expectedJSON != (bodyType == models.JSON) || (tc.HTTPResp.Body == "") != (actualResponse.Body == "")
	compareNonJSON := compareAll || provenswitch.On() || kindDiffers

	var jsonComparisonResult matcherUtils.JSONComparisonResult
	var jwtResignedFields []string
	var protobufCompared protobuf.Comparison
	protobufDamaged, isProtobuf := false, false
	// Protobuf that also reads as JSON (a string of ten digits: LF, LF,
	// digits) is asserted as that JSON always was.
	asserted := compareNonJSON || expectedJSON
	if !undecodedBody && !skipBody && !tc.HTTPResp.BodySkipped {
		protobufCompared, protobufDamaged, isProtobuf = compareProtobuf(&tc.HTTPResp, actualResponse, bodyNoise, ignoreOrdering, asserted)
	}
	if isProtobuf {
		bodyType = models.Protobuf
		row := &res.BodyResult[0]
		row.Type = bodyType
		switch {
		case protobufDamaged:
			row.FieldDiff = &models.FieldDiff{RecordingDamaged: true}
		case protobufCompared.Equal:
			bodyActuallyCompared = true
		default:
			row.FieldDiff = protobufCompared.FieldDiff(bodyNoise, noise)
			// Reported, and asserted only where the body was before it was
			// compared by field: a recording made until then has no noise on
			// the fields that change on every run.
			if asserted {
				bodyActuallyCompared = true
				pass = false
			}
		}
		if len(protobufCompared.InvalidNoise) > 0 && emitFailureLogs {
			logger.Warn("these body noise entries have a pattern that does not compile, so they ignore nothing; fix the pattern",
				zap.String("testcase", tc.Name), zap.Strings("noise", protobufCompared.InvalidNoise))
		}
	} else if undecodedBody {
		if !skipBody && !tc.HTTPResp.BodySkipped {
			bodyActuallyCompared = true
			if tc.HTTPResp.BodyUndecoded != actualResponse.BodyUndecoded || !bytes.Equal(tc.HTTPResp.EffectiveBodyBytes(), actualResponse.EffectiveBodyBytes()) {
				pass = false
			}
		}
	} else if !skipBody && bodyType == models.JSON && expectedJSON {
		bodyActuallyCompared = true
		//validate the stored json
		validatedJSON, err := matcherUtils.ValidateAndMarshalJSON(logger, &cleanExp, &cleanAct)
		if err != nil {
			return false, res
		}
		if validatedJSON.IsIdentical() {
			jsonComparisonResult, err = matcherUtils.JSONDiffWithNoiseControl(validatedJSON, bodyNoise, ignoreOrdering, logger)
			pass = jsonComparisonResult.IsExact()
			if err != nil {
				return false, res
			}
			if pass {
				jwtResignedFields = append(jwtResignedFields, jsonComparisonResult.JWTResignedFields()...)
			}
		} else {
			pass = false
		}

		// debug log for cleanExp and cleanAct
		// Their sizes, never the bodies: they are the recorded and the
		// app's answers.
		logger.Debug("compared bodies", zap.Int("expected_bytes", len(cleanExp)), zap.Int("actual_bytes", len(cleanAct)))
	} else {
		// Skip the comparison of a non-JSON body of the recorded kind, with
		// the switch off and no --compare-all (compareNonJSON above).
		if !compareNonJSON && bodyType != models.JSON {
			logger.Debug("Skipping body comparison for non-JSON response", zap.String("bodyType", string(bodyType)))
			// Mark body as passing when compareAll is false and body is not JSON
		} else if !skipBody {
			bodyActuallyCompared = true
			// A body that is a presigned URL or a re-signed JWT is compared
			// by its grammar (matcher presigned.go, signed_jwt.go).
			if tc.HTTPResp.Body != actualResponse.Body && !matcherUtils.SamePresignedSigV4(tc.HTTPResp.Body, actualResponse.Body) {
				if matcherUtils.SameSignedJWTExceptTimeAndSig(tc.HTTPResp.Body, actualResponse.Body) {
					jwtResignedFields = append(jwtResignedFields, "body")
				} else {
					pass = false
				}
			}
		}
	}

	res.BodyResult[0].Normal = pass

	// A body that failed while carrying noise is the one moment the user needs to
	// know that some of that noise is inert: the report names a field they
	// believe they already excluded. Only on a JSON failure — noise paths address
	// JSON fields, so on any other body every entry would read as dead and the
	// advice would be nonsense. Only on failure, so the happy path pays nothing
	// for the extra walk.
	//
	// tcBodyNoise, not the merged map: a globalNoise entry applies to every
	// endpoint by design, so naming it dead on each case that happens not to have
	// that field would emit a line per failing case and bury the real failures.
	// Only the test case's own recorded noise is a claim about THIS response.
	if !pass && !skipBody && bodyType == models.JSON {
		matcherUtils.WarnUnmatchableBodyNoise(logger, tc.Name, tcBodyNoise, tc.HTTPResp.Body, actualResponse.Body)
	}

	// Test-response header comparison order:
	//  1. CompareHeaders applies user-configured and learned-value-shape header
	//     noise patterns.
	//  2. WithAbsentResponseHeaders excuses recorded response headers absent
	//     from live (agent_headers) when not protected. Runs BEFORE
	//     envrewrite.ApplyHTTPResponse so absent response headers take strict
	//     precedence over env-rewrite noise when both could claim an absent
	//     response header.
	//  3. envrewrite.ApplyHTTPResponse classifies remaining non-normal header
	//     (and body) diffs explained by admission env rewrites, respecting
	//     explicit user regex constraints in headerNoise. Protected header rows
	//     on the canonical protect list (models.IsProtectedHeader) are
	//     snapshotted by key and value before the hook and restored (or
	//     re-appended if dropped or renamed) afterward, and any EnvNoise
	//     entries targeting protected headers are stripped.
	//  4. autoHeaderNoise (volatile headers), Content-Length, and body digests.
	headersMatched := matcherUtils.CompareHeaders(pkg.ToHTTPHeader(tc.HTTPResp.Header), pkg.ToHTTPHeader(actualResponse.Header), hRes, headerNoise)
	res.HeadersResult = *hRes
	jwtResignedFields = append(jwtResignedFields, resignedJWTHeaderFields(res.HeadersResult, headerNoise)...)
	// Strict presence invariant for absent response headers: only
	// hr.Expected.Value != nil && hr.Actual.Value == nil is eligible; a value
	// mismatch (both non-nil) or an extra live header (Expected.Value == nil)
	// is NEVER excused.
	if !headersMatched && len(mo.absentResponseHeaders) > 0 {
		anyExcused := false
		for i := range res.HeadersResult {
			hr := &res.HeadersResult[i]
			if hr.Normal || hr.Expected.Value == nil || hr.Actual.Value != nil {
				continue
			}
			lk := strings.ToLower(strings.TrimSpace(hr.Expected.Key))
			if lk == "" || models.IsProtectedHeader(lk) {
				continue
			}
			if _, ok := mo.absentResponseHeaders[lk]; ok {
				logger.Debug("excusing absent response header",
					zap.String("header", hr.Expected.Key))
				hr.Normal = true
				anyExcused = true
				if mo.onAbsentResponseHeaderExcused != nil {
					mo.onAbsentResponseHeaderExcused(lk)
				}
			}
		}
		if anyExcused {
			headersMatched = true
			for _, hr := range res.HeadersResult {
				if !hr.Normal {
					headersMatched = false
					break
				}
			}
		}
	}
	if len(mo.envRewrites) > 0 {
		// Hard-deny the canonical protect list at this OSS seam regardless of
		// hook mutations: snapshot protected header rows by lowercased key and
		// value before the hook, restore (or re-append if dropped/renamed) them
		// afterward, and strip any EnvNoise entry targeting a protected header.
		protectedSnap := snapshotProtectedHeaderRows(res.HeadersResult)
		bodyResolved := envrewrite.ApplyHTTPResponse(res, bodyNoise, headerNoise, ignoreOrdering, mo.envRewrites)
		res.HeadersResult = restoreProtectedHeaderRows(res.HeadersResult, protectedSnap)
		if len(res.EnvNoise) > 0 {
			kept := res.EnvNoise[:0]
			for _, hit := range res.EnvNoise {
				if isProtectedHTTPEnvNoiseField(hit.Field) {
					continue
				}
				kept = append(kept, hit)
			}
			if len(kept) == 0 {
				res.EnvNoise = nil
			} else {
				res.EnvNoise = kept
			}
		}
		if bodyResolved {
			bodyActuallyCompared = true
			if !tc.HTTPResp.BodySkipped || bodySizeResult.Normal {
				pass = true
			}
		}
		headersMatched = true
		for _, hr := range res.HeadersResult {
			if !hr.Normal {
				headersMatched = false
				break
			}
		}
	}
	if !headersMatched {
		// A header the noise applied to this test lets vary only within patterns, a
		// side's value outside them: why it is compared, legibly.
		for _, why := range matcherUtils.HeaderPatternWhys(*hRes, headerNoise) {
			logger.Warn("a noise pattern does not excuse a field", zap.String("testCase", tc.Name), zap.String("reason", why))
		}

		// Forgive a VALUE difference on a header the server mints fresh per call.
		//
		// Applied to the comparison RESULT, deliberately not by seeding
		// headerNoise: that map is resolved by matcher.SubstringKeyMatch, which
		// uses strings.Contains, so a "date" entry would also swallow
		// "X-Candidate-Id" and "X-Validate-Token" — headers that merely contain
		// the word. Matching the result's key exactly confines the forgiveness to
		// the header it was meant for.
		//
		// Only when BOTH sides carried the header. CompareHeaders reports a
		// missing or unexpected header with a nil Value on the absent side, and
		// those stay failures: a server that stops emitting X-Request-Id, or
		// starts emitting one it never did, is a real change and must not be
		// hidden by a rule about values.
		if mo.autoHeaderNoise {
			for i := range res.HeadersResult {
				hr := &res.HeadersResult[i]
				if hr.Normal || hr.Expected.Value == nil || hr.Actual.Value == nil {
					continue
				}
				name := hr.Expected.Key
				if name == "" {
					name = hr.Actual.Key
				}
				// An explicit user pattern outranks this. If the user wrote a
				// regex for this header they narrowed it on purpose, and
				// CompareHeaders already judged the replayed value against it —
				// widening that into a blanket ignore would silently discard the
				// constraint. Resolved through SubstringKeyMatch so the lookup
				// sees the entry exactly as CompareHeaders did, whatever the
				// user's casing. (An UNCONDITIONAL user entry never reaches here:
				// CompareHeaders would already have marked the header normal.)
				if patterns, constrained := matcherUtils.SubstringKeyMatch(name, headerNoise); constrained && len(patterns) > 0 {
					continue
				}
				if models.IsVolatileResponseHeader(name) {
					logger.Debug("ignoring value drift on a per-request-volatile response header",
						zap.String("header", name))
					hr.Normal = true
				}
			}
		}

		// If body matches but content-length differs, ignore the content-length
		// difference. The body "matches" only when it was compared and was
		// the same, when the test case's noise excludes it whole, or, with the
		// switch off and no --compare-all, when it is a non-JSON body of the
		// recorded kind, left uncompared and its length excused as before.
		// A body of another kind is always compared, and under the switch
		// every body is, so neither excuses a length that changed unless
		// the test case's noise excludes the body whole.
		if res.BodyResult[0].Normal {
			for i := range res.HeadersResult {
				if strings.ToLower(res.HeadersResult[i].Expected.Key) == "content-length" && !res.HeadersResult[i].Normal {
					logger.Debug("Ignoring Content-Length mismatch since body content is identical",
						zap.String("expected", strings.Join(res.HeadersResult[i].Expected.Value, ",")),
						zap.String("actual", strings.Join(res.HeadersResult[i].Actual.Value, ",")))
					res.HeadersResult[i].Normal = true
				}
			}
		}

		// Same idea as Content-Length above, for headers that are a DIGEST of the
		// body rather than its length.
		//
		// When the body comparison passed only BECAUSE a field was noised, the
		// bytes still differ — so ETag / Content-MD5 / Digest, which the server
		// computes from those bytes, differ too. Asserting them byte-for-byte
		// silently re-imposes the exact equality the noise deliberately waived:
		// noise on a body field is defeated by a header nobody configured. That is
		// the residual node-jwt failure — a JWT whose `iat` lands either side of a
		// second boundary changes the body, and the ETag with it.
		//
		// Deliberately NARROWER than the Content-Length rule: it also requires the
		// raw bodies to actually DIFFER. If the bytes are identical and the digest
		// is not, the server is minting a non-deterministic ETag, which is a real
		// defect and must still fail. And this is not the same as adding "etag" to
		// models.IsVolatileResponseHeader — that would ignore it unconditionally,
		// including when the body failed. Here, if the body fails, everything
		// still fails.
		// Gated on the same opt-in as the volatile-header block above. Leaving it
		// ungated would forgive ETag/Digest for a user who explicitly passed
		// --disableAutoHeaderNoise, and for the enterprise and k8s-proxy callers
		// that invoke Match with no MatchOption at all -- a silent behaviour change
		// in another repo, which is the exact thing MatchOption exists to prevent.
		//
		// Each remaining clause is load-bearing; I verified by differential sweep
		// that dropping any one changes real verdicts:
		//
		//   bodyActuallyCompared  -- `pass` starts true, so BodyResult[0].Normal is
		//     ALSO true on every path that never compared a body (non-JSON with
		//     compareAll off, skipBody, wildcard noise, the >1MB BodySkipped path
		//     whose actual body is cleared). Without this, a totally different HTML
		//     body with NO noise configured would have its ETag forgiven -- and for
		//     a non-JSON response that digest is the ONLY remaining signal that the
		//     representation changed.
		//   BodyResult[0].Normal  -- if the body failed, everything still fails.
		//   raw bytes differ      -- identical bytes with a differing digest means a
		//     non-deterministic ETag, which is a real defect and must still fail.
		if mo.autoHeaderNoise && bodyActuallyCompared &&
			res.BodyResult[0].Normal && tc.HTTPResp.Body != actualResponse.Body {
			for i := range res.HeadersResult {
				hr := &res.HeadersResult[i]
				// Presence is still asserted, exactly as the block above does it: a
				// server that STOPS emitting an ETag, or starts emitting a Digest it
				// never did, is a real change. CompareHeaders reports those with a
				// nil Value on the absent side.
				if hr.Normal || hr.Expected.Value == nil || hr.Actual.Value == nil {
					continue
				}
				name := hr.Expected.Key
				if name == "" {
					name = hr.Actual.Key
				}
				// An explicit user pattern outranks this, same as above. If the user
				// wrote a regex for this header they narrowed it deliberately and
				// CompareHeaders already judged the replayed value against it;
				// overriding that would silently discard their constraint.
				if patterns, constrained := matcherUtils.SubstringKeyMatch(name, headerNoise); constrained && len(patterns) > 0 {
					continue
				}
				if isBodyDigestHeader(strings.ToLower(name)) {
					logger.Debug("ignoring a body-digest header whose body passed only via noise",
						zap.String("header", name))
					hr.Normal = true
				}
			}
		}
	}

	// A templated body this run's values rewrote (WithRecordedBody): its
	// recorded digest headers were computed over the body as recorded, which
	// the answer no longer has on purpose. One that is a digest of the
	// recorded body is asserted as that digest of the answer's body; any
	// other is left as compared above, as written.
	if mo.recordedBody != nil && *mo.recordedBody != tc.HTTPResp.Body {
		assertRenderedDigests(res, *mo.recordedBody, actualResponse.Body, headerNoise, logger)
	}

	// Check if there are still any header mismatches after ignoring content-length
	for _, hr := range res.HeadersResult {
		if !hr.Normal {
			pass = false
			break
		}
	}
	if tc.HTTPResp.StatusCode == actualResponse.StatusCode {
		res.StatusCode.Normal = true
	} else {
		pass = false
	}

	skipSuccessMsg := false
	// When the test case's assertions judge its answer in place of this
	// comparison, the console says what they say (below), not what the
	// comparison found: no diff, no failure for an answer they pass.
	assertionsJudge := AssertionsReplaceComparison(tc)
	if !pass {
		isStatusMismatch := false
		isHeaderMismatch := false
		isBodyMismatch := false

		logDiffs := matcherUtils.NewDiffsPrinterOut(mo.console, tc.Name)
		newLogger := ppNew234()
		newLogger.SetOutput(mo.out())
		newLogger.WithLineInfo = false
		newLogger.SetColorScheme(models.GetFailingColorScheme())
		var logs = ""

		logs = logs + newLogger.Sprintf("Testrun failed for testcase with id: %s\n\n--------------------------------------------------------------------\n\n", tc.Name)

		// ------------ DIFFS RELATED CODE -----------
		if !res.StatusCode.Normal {
			logDiffs.PushStatusDiff(fmtSprint234(res.StatusCode.Expected), fmtSprint234(res.StatusCode.Actual))
			isStatusMismatch = true
		} else {
			isStatusMismatch = false
		}

		var (
			actualHeader   = map[string][]string{}
			expectedHeader = map[string][]string{}
		)

		for _, j := range res.HeadersResult {
			var actualValue []string
			var expectedValue []string
			if !j.Normal {
				actualValue = append(actualValue, j.Actual.Value...)
				expectedValue = append(expectedValue, j.Expected.Value...)
			}
			if len(actualValue) != len(expectedValue) {
				isHeaderMismatch = true
				actualHeader[j.Actual.Key] = actualValue
				expectedHeader[j.Expected.Key] = expectedValue
			} else {
				for i, v := range actualValue {
					if v != expectedValue[i] {
						isHeaderMismatch = true
						actualHeader[j.Actual.Key] = actualValue
						expectedHeader[j.Expected.Key] = expectedValue
						break
					}
				}
			}
		}

		if isHeaderMismatch {
			for i, j := range expectedHeader {
				logDiffs.PushHeaderDiff(fmtSprint234(j), fmtSprint234(actualHeader[i]), i, headerNoise)
			}
		}

		actRespBodyType := pkg.GuessContentType([]byte(actualResponse.Body))
		expRespBodyType := pkg.GuessContentType([]byte(tc.HTTPResp.Body))

		if !res.BodyResult[0].Normal {
			if undecodedBody {
				isBodyMismatch = true
				logDiffs.PushBodyDiff(fmtSprint234(expDisplay), fmtSprint234(actDisplay), bodyNoise)
			} else if isProtobuf {
				isBodyMismatch = true
				logDiffs.PushBodyDiff(protobufCompared.Expected, protobufCompared.Actual, bodyNoise)
			} else {
				if actRespBodyType != expRespBodyType {
					actRespBodyType = models.UnknownType
				}

				switch actRespBodyType {
				case models.JSON:
					// Only explains the verdict already reached above: what differs,
					// as written. Nothing here is matched by value, and nothing here
					// changes pass.
					validatedJSON, err := matcherUtils.ValidateAndMarshalJSON(logger, &cleanExp, &cleanAct)
					if err != nil {
						return false, res
					}
					isBodyMismatch = false
					if validatedJSON.IsIdentical() {
						jsonComparisonResult, err = matcherUtils.JSONDiffWithNoiseControl(validatedJSON, bodyNoise, ignoreOrdering, logger)
						if err != nil {
							return false, res
						}
						if !jsonComparisonResult.IsExact() {
							isBodyMismatch = true
						}
					} else {
						isBodyMismatch = true
					}
					patch, err := jsondiff.Compare(cleanExp, cleanAct)
					if err != nil {
						logger.Debug("failed to compute json diff", zap.Error(err))
					}
					for _, op := range patch {
						if jsonComparisonResult.Matches() {
							logDiffs.SetHasarrayIndexMismatch(true)
							logDiffs.PushFooterDiff(strings.Join(jsonComparisonResult.Differences(), ", "))
						}
						logDiffs.PushBodyDiff(fmtSprint234(op.OldValue), fmtSprint234(op.Value), bodyNoise)
					}
				default: // right now for every other type we would do a simple comparison, till we don't have dedicated logic for other types.
					if tc.HTTPResp.Body != actualResponse.Body {
						isBodyMismatch = true
					}
					logDiffs.PushBodyDiff(fmtSprint234(tc.HTTPResp.Body), fmtSprint234(actualResponse.Body), bodyNoise)
				}
			}
		}

		currentRisk := models.None
		var currentCategories []models.FailureCategory

		// 1) Status code mismatch => HIGH & Broken (contract-level)
		if isStatusMismatch {
			currentRisk = models.High
			currentCategories = append(currentCategories, models.StatusCodeChanged)
		}

		//  2. Header mismatches => MEDIUM normally (schema unchanged: value-only),
		//     but Content-Type change => HIGH & Broken
		if isHeaderMismatch {
			currentCategories = append(currentCategories, models.HeaderChanged)

			headerRisk := models.Medium // default for header diffs

			if expVals, ok := expectedHeader["Content-Type"]; ok {
				actVals := actualHeader["Content-Type"]
				if !matcherUtils.CompareSlicesIgnoreOrder(expVals, actVals) {
					headerRisk = models.High
				}
			}

			currentRisk = matcherUtils.MaxRisk(currentRisk, headerRisk)

			// keep your logging of header diffs as-is
			for k, v := range expectedHeader {
				logDiffs.PushHeaderDiff(fmtSprint234(v), fmtSprint234(actualHeader[k]), k, headerNoise)
			}
		}

		// 3) Body mismatches
		var bodyAssessment *models.FailureAssessment
		if isBodyMismatch {
			if assess := protobufCompared.Grade(); isProtobuf && assess != nil {
				currentRisk = matcherUtils.MaxRisk(currentRisk, assess.Risk)
				currentCategories = append(currentCategories, assess.Category...)
				bodyAssessment = assess
			} else if actRespBodyType == models.JSON && expRespBodyType == models.JSON {
				if assess, err := matcherUtils.ComputeFailureAssessmentJSON(cleanExp, cleanAct, bodyNoise, ignoreOrdering); err == nil && assess != nil {
					currentRisk = matcherUtils.MaxRisk(currentRisk, assess.Risk)
					currentCategories = append(currentCategories, assess.Category...)
					bodyAssessment = assess
				} else {
					// couldn't classify → conservative
					currentRisk = models.High
					currentCategories = append(currentCategories, models.InternalFailure)
				}
			} else {
				// Non-JSON body mismatch: cannot noise-mask or classify precisely → treat as Broken
				currentRisk = models.High
				currentCategories = append(currentCategories, models.SchemaBroken)
			}
		}

		// Remove duplicates
		catMap := make(map[models.FailureCategory]bool)
		uniqueCategories := []models.FailureCategory{}
		for _, cat := range currentCategories {
			if !catMap[cat] {
				catMap[cat] = true
				uniqueCategories = append(uniqueCategories, cat)
			}
		}

		res.FailureInfo = models.FailureInfo{
			Risk:       currentRisk,
			Category:   uniqueCategories,
			Assessment: bodyAssessment,
		}

		isBodySizeMismatch := tc.HTTPResp.BodySkipped && !bodySizeResult.Normal

		if isStatusMismatch || isHeaderMismatch || isBodyMismatch || isBodySizeMismatch {
			if isBodySizeMismatch {
				logDiffs.PushBodyDiff(
					fmtSprint234(fmt.Sprintf("body_size: %d bytes", bodySizeResult.Expected)),
					fmtSprint234(fmt.Sprintf("body_size: %d bytes", bodySizeResult.Actual)),
					nil,
				)
			}

			if emitFailureLogs && !assertionsJudge {
				_, err := newLogger.Printf(logs)
				if err != nil {
					utils.LogError(logger, err, "failed to print the logs")
				}

				err = logDiffs.Render()
				if err != nil {
					utils.LogError(logger, err, "failed to render the diffs")
				}
			}
		}
		// The diff printing above never turns a failure into a pass: the
		// verdict is the comparison's, made before it, and a failure never
		// prints the success line.
		skipSuccessMsg = true
	}

	if assertionsJudge {
		// The assertions' verdict, the line that says it and, under that
		// line, what each assertion that fails says, as a comparison's diff
		// is printed under its line: printed above it, they would sit under
		// the previous test case's line. AssertionMatch only reads tc and the
		// answer, so the second call says what the first found. Compared
		// quietly (emitFailureLogs false), nothing is said, an assertion's
		// failure included: a caller that compares again with its logs on
		// (compareHTTPRespForReplay) says it then, once.
		//
		// They judge the answer in place of the whole comparison, the body
		// size of a recording that kept no body (BodySkipped) included, and
		// read its body as it came, not the one cleared above for that
		// comparison; the result keeps no more of it than the comparison's
		// does.
		judged := actualResponse
		if tc.HTTPResp.BodySkipped {
			received := *actualResponse
			received.Body = receivedBody
			judged = &received
		}
		pass, res := AssertionMatch(tc, judged, zap.NewNop())
		if emitFailureLogs {
			if pass {
				PrintPassLine(tc, logger, opts...)
			} else {
				printFailLine(tc, logger, mo.out())
				AssertionMatch(tc, judged, logger)
			}
		}
		res.BodyResult[0].Actual = actualResponse.Body
		return pass, res
	}

	if pass && len(jwtResignedFields) > 0 {
		sort.Strings(jwtResignedFields)
		jwtResignedFields = slices.Compact(jwtResignedFields)
		notice := fmt.Sprintf("%s (%s)", matcherUtils.SignedJWTNoticeText, strings.Join(jwtResignedFields, ", "))
		res.MatchNotices = append(res.MatchNotices, notice)
		logger.Info(matcherUtils.SignedJWTNoticeText,
			zap.String("testCase", tc.Name),
			zap.Strings("fields", jwtResignedFields))
	}

	// When emitFailureLogs is false, caller is handling logging themselves (e.g., streaming comparison)
	// so we skip the success message as well
	if !skipSuccessMsg && emitFailureLogs {
		PrintPassLine(tc, logger, opts...)
		if pass {
			PrintMatchNotices(tc, res, logger, opts...)
		}
	}

	return pass, res
}

// PrintMatchNotices prints any non-failing match notices recorded on res (for
// example, a re-signed JWT notice) to the configured console output.
func PrintMatchNotices(tc *models.TestCase, res *models.Result, logger *zap.Logger, opts ...MatchOption) {
	if tc == nil || res == nil || len(res.MatchNotices) == 0 {
		return
	}
	var mo matchOptions
	for _, o := range opts {
		o(&mo)
	}
	if mo.noPassLine {
		return
	}
	for _, notice := range res.MatchNotices {
		if _, err := fmt.Fprintf(mo.out(), "Notice (%s): %s\n", tc.Name, notice); err != nil {
			utils.LogError(logger, err, "failed to print match notice")
		}
	}
}

func resignedJWTHeaderFields(rows []models.HeaderResult, headerNoise map[string][]string) []string {
	for k := range headerNoise {
		if strings.EqualFold(strings.TrimSpace(k), "header") {
			return nil
		}
	}
	var fields []string
	for _, hr := range rows {
		if !hr.Normal || len(hr.Expected.Value) == 0 || len(hr.Expected.Value) != len(hr.Actual.Value) {
			continue
		}
		if _, noisy := matcherUtils.SubstringKeyMatch(hr.Expected.Key, headerNoise); noisy {
			continue
		}
		for i, exp := range hr.Expected.Value {
			act := hr.Actual.Value[i]
			if exp != act && matcherUtils.SameSignedJWTExceptTimeAndSig(exp, act) {
				fields = append(fields, "header."+hr.Expected.Key)
				break
			}
		}
	}
	return fields
}

// printFailLine prints the "Testrun failed" line for tc on out, as Match
// prints it above a comparison's diff, for a test case its assertions fail.
func printFailLine(tc *models.TestCase, logger *zap.Logger, out io.Writer) {
	newLogger := ppNew234()
	newLogger.SetOutput(out)
	newLogger.WithLineInfo = false
	newLogger.SetColorScheme(models.GetFailingColorScheme())
	if _, err := newLogger.Printf(newLogger.Sprintf("Testrun failed for testcase with id: %s\n\n--------------------------------------------------------------------\n\n", tc.Name)); err != nil {
		utils.LogError(logger, err, "failed to print the logs")
	}
}

// AssertionsReplaceComparison reports whether tc's assertions judge its
// answer in place of the comparison above: Match then returns what
// AssertionMatch says, which reads only what each assertion names. It holds
// whenever tc has an assertion other than its noise. Noise, an empty one
// included, judges nothing: a test case with nothing else is compared.
func AssertionsReplaceComparison(tc *models.TestCase) bool {
	for name := range tc.Assertions {
		if name != models.NoiseAssertion {
			return true
		}
	}
	return false
}

// AssertionsUntieBody names the assertions that judge tc's answer in place of
// its comparison (AssertionsReplaceComparison) when none of them reads the
// whole body, or "" otherwise. json_equal compares the body as written; every
// other assertion reads a status, a header or the subset json_contains names,
// so no comparison of the elements of a body array is made, and nothing ties
// a value inside one to its element. keploy test refuses a template use there
// under test.ignoreOrdering, and keploy templatize writes none, through this
// one predicate.
func AssertionsUntieBody(tc *models.TestCase) string {
	if !AssertionsReplaceComparison(tc) {
		return ""
	}
	if _, whole := tc.Assertions[models.JsonEqual]; whole {
		return ""
	}
	names := make([]string, 0, len(tc.Assertions))
	for name := range tc.Assertions {
		if name != models.NoiseAssertion {
			names = append(names, string(name))
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// AssertionMatch checks the assertions in the test case against the actual response, if all of the assertions pass, it returns true, it doesn't care about other parameters of the response,
// and make the test case pass.

// Assignable global variables for system and utility functions
var fmtSprintf234 = fmt.Sprintf
var strconvAtoi234 = strconv.Atoi

func AssertionMatch(tc *models.TestCase, actualResponse *models.HTTPResp, logger *zap.Logger) (bool, *models.Result) {
	pass := true
	// statusFailed: a status assertion failed. Only then is the status a
	// difference: a test case that failed on a header alone did not judge it.
	statusFailed := false
	// asked is what each failed status assertion asked for (IntResult.
	// ExpectedText); Expected stays the recorded status.
	var asked []string
	res := &models.Result{
		StatusCode: models.IntResult{
			Normal:   false,
			Expected: tc.HTTPResp.StatusCode,
			Actual:   actualResponse.StatusCode,
		},
		BodyResult: []models.BodyResult{{
			Normal:   false,
			Expected: tc.HTTPResp.Body,
			Actual:   actualResponse.Body,
		}},
	}

	for assertionName, value := range tc.Assertions {
		switch assertionName {

		case models.StatusCode:
			expected, err := toInt(value)
			if err != nil || expected != actualResponse.StatusCode {
				pass, statusFailed = false, true
				if err == nil {
					asked = append(asked, fmtSprintf234("%d", expected))
				} else {
					asked = append(asked, "an unreadable status_code assertion")
				}
				logger.Error("status_code assertion failed", zap.Int("expected", expected), zap.Int("actual", actualResponse.StatusCode))
			}

		case models.StatusCodeClass:
			class := toString(value)
			var classStr string
			if len(class) == 3 {
				// handle if class given is status code without xx, e.g. 200
				if class[1:] != "xx" {
					classStr = fmtSprintf234("%cxx", class[0])
				} else {
					classStr = class
				}
			} else {
				classStr = class
			}
			actualClass := fmtSprintf234("%dxx", actualResponse.StatusCode/100)
			if classStr != actualClass {
				pass, statusFailed = false, true
				if classStr == "" {
					asked = append(asked, "an empty status_code_class assertion")
				} else {
					asked = append(asked, classStr)
				}
				logger.Error("status_code_class assertion failed", zap.String("expected", class), zap.String("actual", actualClass))
			}

		case models.StatusCodeIn:
			codes := toStringSlice(value)
			var ints []int
			for _, s := range codes {
				if i, err := strconvAtoi234(s); err == nil {
					ints = append(ints, i)
				}
			}
			if len(ints) == 0 {
				pass, statusFailed = false, true
				asked = append(asked, "an unreadable status_code_in assertion")
				logUnreadableAssertion(logger, assertionName, value, "a list of status codes")
				continue
			}
			found := false
			for _, c := range ints {
				if c == actualResponse.StatusCode {
					found = true
					break
				}
			}
			if !found {
				pass, statusFailed = false, true
				parts := make([]string, len(ints))
				for i, c := range ints {
					parts[i] = fmtSprintf234("%d", c)
				}
				asked = append(asked, "one of "+strings.Join(parts, ", "))
				logger.Error("status_code_in assertion failed", zap.Ints("expectedCodes", ints), zap.Int("actual", actualResponse.StatusCode))
			}

		case models.HeaderEqual:
			// value should be a map[string]interface{} → we convert to map[string]string
			hm, ok := toStringMap(value)
			if !ok {
				pass = false
				logUnreadableAssertion(logger, assertionName, value, "a map of header names to values")
				continue
			}
			for header, exp := range hm {
				act, ok := answerHeader(actualResponse.Header, header)
				if !ok || act != exp {
					pass = false
					// The header's name and the values' sizes, never the
					// values: a header holds a session's cookie, a token.
					// The test report says how the answer differs.
					logger.Error("header_equal assertion failed",
						zap.String("header", header),
						zap.Int("expected_bytes", len(exp)),
						zap.Bool("present", ok),
						zap.Int("actual_bytes", len(act)),
					)
				}
			}

		case models.HeaderContains:
			hm, ok := toStringMap(value)
			if !ok {
				pass = false
				logUnreadableAssertion(logger, assertionName, value, "a map of header names to substrings")
				continue
			}
			for header, exp := range hm {
				act, ok := answerHeader(actualResponse.Header, header)
				if !ok || !strings.Contains(act, exp) {
					pass = false
					logger.Error("header_contains assertion failed",
						zap.String("header", header),
						zap.Int("expected_substr_bytes", len(exp)),
						zap.Bool("present", ok),
						zap.Int("actual_bytes", len(act)),
					)
				}
			}

		case models.HeaderExists:
			switch v := value.(type) {

			// a flat slice of header names
			case []interface{}:
				for _, item := range v {
					hdr := fmtSprint234(item)
					if _, ok := answerHeader(actualResponse.Header, hdr); !ok {
						pass = false
						logger.Error("header_exists assertion failed", zap.String("header", hdr))
					}
				}

			// a map[string]… where the keys are header names
			case map[string]interface{}:
				for hdr := range v {
					if _, ok := answerHeader(actualResponse.Header, hdr); !ok {
						pass = false
						logger.Error("header_exists assertion failed", zap.String("header", hdr))
					}
				}

			case map[models.AssertionType]interface{}:
				for kt := range v {
					hdr := string(kt)
					if _, ok := answerHeader(actualResponse.Header, hdr); !ok {
						pass = false
						logger.Error("header_exists assertion failed", zap.String("header", hdr))
					}
				}

			default:
				pass = false
				logger.Error("header_exists: unsupported format, expected slice or map", zap.String("value_type", fmt.Sprintf("%T", value)))
			}

		case models.HeaderMatches:
			// value should be a map[string]interface{} → convert to map[string]string
			hm, ok := toStringMap(value)
			if !ok {
				pass = false
				logUnreadableAssertion(logger, assertionName, value, "a map of header names to patterns")
				continue
			}
			for header, pattern := range hm {
				act, ok := answerHeader(actualResponse.Header, header)
				if !ok {
					pass = false
					logger.Error("header_matches: header not found", zap.String("header", header))
					continue
				}
				if matched, err := regexp.MatchString(pattern, act); err != nil || !matched {
					pass = false
					// The pattern's size too: an assertion's pattern can
					// be a literal value (^session=...$), as an expected
					// header can.
					logger.Error("header_matches assertion failed",
						zap.String("header", header),
						zap.Int("pattern_bytes", len(pattern)),
						zap.Int("actual_bytes", len(act)),
						// Not the compile error: it quotes the pattern.
						zap.Bool("pattern_compiles", err == nil),
					)
				}
			}

		case models.JsonEqual:
			if tc.HTTPResp.BodySkipped {
				// The recording kept no body to compare the answer's with: an
				// unread body never passes.
				pass = false
				logger.Error("json_equal assertion cannot be judged: the recording kept no body to compare with (it was over 1 MB, so only its size was recorded)",
					zap.Int64("recordedBodySize", tc.HTTPResp.BodySize))
				continue
			}
			expJSON := tc.HTTPResp.Body
			actJSON := actualResponse.Body
			if expJSON != actJSON {
				pass = false
				logger.Error("json_equal assertion failed", zap.Int("expected_bytes", len(expJSON)), zap.Int("actual_bytes", len(actJSON)))
			}

		case models.JsonContains:
			expectedMap, ok := toJSONObject(value)
			if !ok {
				pass = false
				logUnreadableAssertion(logger, assertionName, value, "a JSON object, as a map or a string")
				continue
			}
			if ok, _ := matcherUtils.JsonContains(actualResponse.Body, expectedMap); !ok {
				pass = false
				logger.Error("json_contains assertion failed", zap.Strings("expected_keys", models.FieldShapes(slices.Sorted(maps.Keys(expectedMap)))))
			}

		case models.NoiseAssertion:
			// Noise is not a judgement of the answer: the comparison reads it.

		default:
			// An assertion this keploy does not implement judges nothing, so
			// it fails the test case rather than pass any answer.
			pass = false
			fields := []zap.Field{zap.String("assertion", string(assertionName)), zap.String("supported", supportedAssertions)}
			if testSuiteAssertions[strings.ToLower(string(assertionName))] {
				fields = append(fields, zap.String("note", "it is an assertion type of keploy's test suites (keploy/tests, steps[].assert), which a recorded test case's assertions do not take"))
			}
			logger.Error("this keploy does not support the test case's assertion "+strconv.Quote(string(assertionName))+", so it fails the test case", fields...)
		}
	}

	if pass {
		res.StatusCode.Normal = true
		res.BodyResult[0].Normal = true
	} else {
		// Exactly when a status assertion failed, whatever order the
		// assertions ran in (a map's).
		res.StatusCode.Normal = !statusFailed
	}
	sort.Strings(asked)
	res.StatusCode.ExpectedText = strings.Join(asked, "; ")

	return pass, res
}

// answerHeader looks up a header of the answer by name, ignoring case, as
// HTTP header names are case-insensitive. The answer's map is keyed by Go's
// canonical form (X-Request-Id), so an assertion that names X-Request-ID or
// content-type would otherwise miss a header the answer carries.
func answerHeader(header map[string]string, name string) (string, bool) {
	if v, ok := header[name]; ok {
		return v, true
	}
	for k, v := range header {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

// supportedAssertions names the assertions AssertionMatch judges.
const supportedAssertions = "status_code, status_code_class, status_code_in, header_equal, header_contains, header_exists, header_matches, json_equal, json_contains (and noise)"

// testSuiteAssertions are the assertion types of keploy's test suites
// (keploy/tests YAML, a step's assert list of {type, key, expected}), which
// api-server and the test-suite runner judge. A recorded test case's
// assertions ({name: value}) have no shape for them.
var testSuiteAssertions = map[string]bool{
	"json_strict_equal": true, "json_path": true, "schema": true, "selected_fields": true, "custom_functions": true,
	"graphql_no_errors": true, "graphql_has_error_code": true, "graphql_error_path_eq": true,
	"graphql_error_message_contains": true, "graphql_data_not_null": true,
}

// logUnreadableAssertion says that an assertion's value is not of the shape it
// takes, so it fails the test case rather than judge against nothing.
func logUnreadableAssertion(logger *zap.Logger, name models.AssertionType, value interface{}, want string) {
	logger.Error(string(name)+" assertion cannot be read, so it fails the test case: its value is not "+want, zap.String("value_type", fmt.Sprintf("%T", value)))
}

func FlattenHTTPResponse(h http.Header, body string) (map[string][]string, error) {
	m := map[string][]string{}
	for k, v := range h {
		m["header."+k] = []string{strings.Join(v, "")}
	}
	err := matcherUtils.AddHTTPBodyToMap(body, m)
	if err != nil {
		return m, err
	}
	return m, nil
}

// isBodyDigestHeader reports whether a response header's value is computed by
// the server FROM the response body, so that a body which passed only via noise
// necessarily changes it too.
//
// Restricted to headers that are a digest of the body and nothing else.
// Content-Length is handled separately above, and headers that merely relate to
// the body (Content-Type, Content-Encoding) are NOT here: those are independent
// of the bytes and a change in one is a real change.
func isBodyDigestHeader(lowerName string) bool { return bodydigest.IsHeader(lowerName) }

// assertRenderedDigests judges each body-digest header of a templated
// response whose recorded value is a digest of the recorded body: the answer
// must carry the same digest of its own body. A header the user's noise
// covers keeps the verdict the noise gave it, and a header absent on either
// side keeps CompareHeaders' verdict.
func assertRenderedDigests(res *models.Result, recordedBody, answerBody string, headerNoise map[string][]string, logger *zap.Logger) {
	_, allNoisy := headerNoise["header"]
	for i := range res.HeadersResult {
		hr := &res.HeadersResult[i]
		if hr.Expected.Value == nil || hr.Actual.Value == nil || allNoisy {
			continue
		}
		name := hr.Expected.Key
		lower := strings.ToLower(name)
		if !isBodyDigestHeader(lower) {
			continue
		}
		if _, noisy := matcherUtils.SubstringKeyMatch(name, headerNoise); noisy {
			continue
		}
		form, ok := bodydigest.Form(lower, strings.Join(hr.Expected.Value, ","), recordedBody)
		if !ok {
			continue
		}
		want := form(answerBody)
		hr.Normal = strings.Join(hr.Actual.Value, ",") == want
		logger.Debug("a digest header of a templated body is asserted over the answer's body",
			zap.String("header", name), zap.Bool("normal", hr.Normal))
	}
}

type protectedHeaderSnapshot struct {
	order []string
	rows  map[string]models.HeaderResult
}

func cloneHeaderResult(hr models.HeaderResult) models.HeaderResult {
	out := hr
	if hr.Expected.Value != nil {
		out.Expected.Value = append([]string(nil), hr.Expected.Value...)
	}
	if hr.Actual.Value != nil {
		out.Actual.Value = append([]string(nil), hr.Actual.Value...)
	}
	return out
}

func headerResultKeyLower(hr models.HeaderResult) string {
	key := hr.Expected.Key
	if key == "" {
		key = hr.Actual.Key
	}
	return strings.ToLower(strings.TrimSpace(key))
}

func snapshotProtectedHeaderRows(rows []models.HeaderResult) protectedHeaderSnapshot {
	var snap protectedHeaderSnapshot
	for _, hr := range rows {
		lk := headerResultKeyLower(hr)
		if lk == "" || !models.IsProtectedHeader(lk) {
			continue
		}
		if snap.rows == nil {
			snap.rows = make(map[string]models.HeaderResult)
		}
		if existing, exists := snap.rows[lk]; !exists {
			snap.order = append(snap.order, lk)
			snap.rows[lk] = cloneHeaderResult(hr)
		} else if existing.Normal && !hr.Normal {
			snap.rows[lk] = cloneHeaderResult(hr)
		}
	}
	return snap
}

func restoreProtectedHeaderRows(rows []models.HeaderResult, snap protectedHeaderSnapshot) []models.HeaderResult {
	if len(snap.rows) == 0 {
		return rows
	}
	seen := make(map[string]bool, len(snap.rows))
	for i := range rows {
		lk := headerResultKeyLower(rows[i])
		if orig, ok := snap.rows[lk]; ok {
			rows[i] = cloneHeaderResult(orig)
			seen[lk] = true
		}
	}
	for _, lk := range snap.order {
		if !seen[lk] {
			rows = append(rows, cloneHeaderResult(snap.rows[lk]))
		}
	}
	return rows
}

func isProtectedHTTPEnvNoiseField(field string) bool {
	lower := strings.ToLower(strings.TrimSpace(field))
	if hdrName, ok := strings.CutPrefix(lower, "header."); ok {
		return models.IsProtectedHeader(hdrName)
	}
	if rest, ok := strings.CutPrefix(lower, "header["); ok {
		if hdrName, ok := strings.CutSuffix(rest, "]"); ok {
			return models.IsProtectedHeader(hdrName)
		}
	}
	return false
}
