package testdb

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/matcher"
	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// buildHTTPSchema assembles the HTTPSchema that will live in a doc's Spec,
// plus adds time-shaped response noise for any field without an existing or
// learned noise entry (Case 37n).
func buildHTTPSchema(tc models.TestCase, logger *zap.Logger) models.HTTPSchema {
	noise := addTimeShapedNoise(tc, tc.Noise, logger)

	httpSchema := models.HTTPSchema{
		Request:  tc.HTTPReq,
		Response: tc.HTTPResp,
		Created:  tc.Created,
		AppPort:  tc.AppPort,
		// The recorded call's client (recorded only: replay does not read it yet).
		ClientAddr: tc.ClientAddr,
		Assertions: func() map[models.AssertionType]interface{} {
			a := map[models.AssertionType]interface{}{}
			for k, v := range tc.Assertions {
				a[k] = v
			}
			if len(noise) > 0 {
				a[models.NoiseAssertion] = noise
			} else {
				// tc.Noise is the case's noise: one cleared there is not
				// brought back from the assertion it was read with.
				delete(a, models.NoiseAssertion)
			}
			return a
		}(),
	}
	httpSchema.Metadata = specMetadata(tc)
	return httpSchema
}

// mergeUnlearnedWriteTimeNoise is the single write-time guard shared by HTTP
// and gRPC encoders: it adds unlearned time-shaped header (exact key) and body
// keys into a clone of noise without overriding existing/learned entries,
// without auto-noising protected headers, and without persisting a non-exact
// body key that would globally/substring-collide with existing noise or any
// non-time path in the same document (Case 37n).
func mergeUnlearnedWriteTimeNoise(
	noise map[string][]string,
	candidateKeys []string,
	nonTimeJSONPaths []string,
	checkProtoscope bool,
) map[string][]string {
	merged := make(map[string][]string, len(noise)+len(candidateKeys))
	for k, v := range noise {
		merged[k] = v
	}
	existingBody, existingHeader, existingSkipBody := matcher.SplitNoise(merged, nil)
	bodyCov := matcher.NewBodyNoiseCoverage(existingBody)
	hasKeyFold := func(target string) bool {
		for k := range merged {
			if strings.EqualFold(k, target) {
				return true
			}
		}
		return false
	}
	for _, k := range candidateKeys {
		if name, isExactHdr := matcher.ParseExactHeaderNoiseKey(k); isExactHdr {
			if !models.IsProtectedHeader(name) && !matcher.HeaderNoiseCovers(existingHeader, name) {
				merged[k] = []string{}
			}
			continue
		}
		if k == "body" {
			if !existingSkipBody && len(existingBody) == 0 && !hasKeyFold("body") {
				merged["body"] = []string{}
			}
			continue
		}
		if rel, isBody := strings.CutPrefix(k, "body."); isBody {
			if existingSkipBody || bodyCov.Covers(rel) {
				continue
			}
			if checkProtoscope && grpcMatcher.ProtoscopeNoiseCovers(existingBody, rel) {
				continue
			}
			if !matcher.WriteTimeBodyKeySafe(rel, existingBody, nonTimeJSONPaths) {
				continue
			}
			merged[k] = []string{}
			continue
		}
	}
	return merged
}

// addTimeShapedNoise adds to noise every response header (as an exact header
// noise key "header.=<name>" so "date" never substring-matches lookalikes, and
// skipping models.IsProtectedHeader) and body field whose values ALL read as a
// time (pkg.IsTimeAt anchored to the response timestamp), ONLY when that field
// does not already carry an explicit or learned entry in noise (Case 37n).
// It clones noise before mutating so the caller's tc.Noise map is never
// modified in place, and handles nil noise safely.
func addTimeShapedNoise(tc models.TestCase, noise map[string][]string, logger *zap.Logger) map[string][]string {
	ref := tc.HTTPResp.Timestamp
	if ref.IsZero() && tc.Created > 0 {
		ref = time.Unix(tc.Created, 0)
	}
	if ref.IsZero() {
		ref = time.Now()
	}
	allTime := func(vals []string) bool {
		if len(vals) == 0 {
			return false
		}
		for _, v := range vals {
			if !pkg.IsTimeAt(v, ref) {
				return false
			}
		}
		return true
	}
	headerTime := func(vals []string) bool {
		for _, v := range vals {
			if pkg.IsTimeAt(v, ref) {
				return true
			}
		}
		return pkg.IsTimeAt(strings.Join(vals, ", "), ref)
	}

	var candidateKeys []string
	for name, vals := range pkg.ToHTTPHeader(tc.HTTPResp.Header) {
		if headerTime(vals) {
			candidateKeys = append(candidateKeys, matcher.ExactHeaderNoiseKey(name))
		}
	}

	var nonTimeJSONPaths []string
	body := tc.HTTPResp.Body
	if json.Valid([]byte(body)) {
		dec := json.NewDecoder(strings.NewReader(body))
		dec.UseNumber()
		var doc interface{}
		if err := dec.Decode(&doc); err != nil {
			utils.LogError(logger, err, "error in parsing http response body")
		} else {
			flat := Flatten(doc)
			jsonBody := false
			rootBodyTime := false
			for rel, vals := range flat {
				if rel == "" {
					if allTime(vals) {
						rootBodyTime = true
					}
					continue
				}
				jsonBody = true
				if !allTime(vals) {
					nonTimeJSONPaths = append(nonTimeJSONPaths, rel)
				}
			}
			if !jsonBody && rootBodyTime {
				candidateKeys = append(candidateKeys, "body")
			}
			if jsonBody {
				for _, rel := range matcher.CollapseIDKeyedPaths(doc, func(rel string) bool { return allTime(flat[rel]) }) {
					candidateKeys = append(candidateKeys, "body."+rel)
				}
			}
		}
	} else if allTime([]string{body}) {
		candidateKeys = append(candidateKeys, "body")
	}
	return mergeUnlearnedWriteTimeNoise(noise, candidateKeys, nonTimeJSONPaths, false)
}

// FlattenHTTPResponse flattens response headers and JSON body leaves into
// dotted keys ("header.X", "body.a.b") for time-shaped noise detection.
func FlattenHTTPResponse(h http.Header, body string) (map[string][]string, error) {
	m := map[string][]string{}
	for k, v := range h {
		m["header."+k] = []string{strings.Join(v, "")}
	}
	if err := AddHTTPBodyToMap(body, m); err != nil {
		return m, err
	}
	return m, nil
}

// AddHTTPBodyToMap flattens a JSON HTTP body into dotted "body.*" entries on m.
func AddHTTPBodyToMap(body string, m map[string][]string) error {
	if json.Valid([]byte(body)) {
		dec := json.NewDecoder(strings.NewReader(body))
		dec.UseNumber()
		var result interface{}
		if err := dec.Decode(&result); err != nil {
			return err
		}
		for k, v := range Flatten(result) {
			nk := "body"
			if k != "" {
				nk = nk + "." + k
			}
			m[nk] = v
		}
	} else {
		m["body"] = []string{body}
	}
	return nil
}

// Flatten returns a flat map of dot-delimited keys for a parsed JSON value.
func Flatten(j interface{}) map[string][]string {
	if j == nil {
		return map[string][]string{"": {""}}
	}
	if num, ok := j.(json.Number); ok {
		return map[string][]string{"": {num.String()}}
	}
	o := make(map[string][]string)
	x := reflect.ValueOf(j)
	switch x.Kind() {
	case reflect.Map:
		m, ok := j.(map[string]interface{})
		if !ok {
			return map[string][]string{}
		}
		if len(m) == 0 {
			return map[string][]string{"": {""}}
		}
		for k, v := range m {
			for nk, nv := range Flatten(v) {
				fk := k
				if nk != "" {
					fk = fk + "." + nk
				}
				o[fk] = append(o[fk], nv...)
			}
		}
	case reflect.Bool:
		o[""] = []string{strconv.FormatBool(x.Bool())}
	case reflect.Float64:
		o[""] = []string{strconv.FormatFloat(x.Float(), 'E', -1, 64)}
	case reflect.String:
		o[""] = []string{x.String()}
	case reflect.Slice:
		child, ok := j.([]interface{})
		if !ok {
			return map[string][]string{}
		}
		if len(child) == 0 {
			return map[string][]string{"": {""}}
		}
		for _, av := range child {
			for nk, nv := range Flatten(av) {
				if ov, exists := o[nk]; exists {
					o[nk] = append(ov, nv...)
				} else {
					o[nk] = nv
				}
			}
		}
	default:
	}
	return o
}

// piiNotes are the anchors that tell a reader what PII masking did to a test
// case: the fields it put fakes in, and what it kept as recorded. They are
// the only anchors a file keeps. The masking stamp is not one of them: it
// signs the case as it was in memory, before the writer named it, so it would
// never verify against the file.
var piiNotes = []string{"keploy_pii_fields", "keploy_pii_unmasked"}

// piiMaskedAnchor holds the masking stamp or, on a case masking emptied because
// it could not be sure of it, piiBlanked. That one is a note as well: without
// it nothing says why the case is empty.
const (
	piiMaskedAnchor = "keploy_pii_masked"
	piiBlanked      = "blanked"
)

// specMetadata builds the spec-level Metadata map carrying the fields that
// persist through the spec rather than the doc: the user-facing description
// and the PII masking notes. Returns nil when there is nothing to carry, so
// specs without metadata keep encoding byte-identically to before. HTTP and
// gRPC specs carry it alike.
func specMetadata(tc models.TestCase) map[string]string {
	var md map[string]string
	set := func(k, v string) {
		if md == nil {
			md = map[string]string{}
		}
		md[k] = v
	}
	if tc.Description != "" {
		set("description", tc.Description)
	}
	for _, k := range piiNotes {
		if len(tc.Anchors[k]) == 0 {
			continue
		}
		// JSON, not a separated list: a note names a field, and a field's
		// name can hold any separator.
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false) // a person reads it in the file
		if err := enc.Encode(tc.Anchors[k]); err == nil {
			set(k, strings.TrimSuffix(b.String(), "\n"))
		}
	}
	if slices.Equal(tc.Anchors[piiMaskedAnchor], []string{piiBlanked}) {
		set(piiMaskedAnchor, piiBlanked)
	}
	return md
}

// readSpecMetadata puts back on tc what specMetadata carried. A note that does
// not parse (edited by hand) is kept as the text it is: it only informs, so it
// must not fail the test case, and dropped, it was gone from the file the next
// time the case was written.
func readSpecMetadata(tc *models.TestCase, md map[string]string) {
	tc.Description = md["description"]
	set := func(k string, v []string) {
		if tc.Anchors == nil {
			tc.Anchors = map[string][]string{}
		}
		tc.Anchors[k] = v
	}
	for _, k := range piiNotes {
		var list []string
		if md[k] == "" {
			continue
		}
		if err := json.Unmarshal([]byte(md[k]), &list); err != nil {
			list = []string{md[k]}
		}
		if len(list) > 0 {
			set(k, list)
		}
	}
	if md[piiMaskedAnchor] == piiBlanked {
		set(piiMaskedAnchor, []string{piiBlanked})
	}
}

// buildGrpcSpec is the gRPC spec both encoders (YAML and JSON) write. A test
// case written again (normalize, an edit, a re-record) keeps every assertion
// it carries -- status_code, json_contains, header checks -- and its
// description, as an HTTP one does: only noise is rebuilt from tc.Noise,
// adding time-shaped noise for response fields without a learned/existing entry
// (Case 37n).
func buildGrpcSpec(tc models.TestCase) models.GrpcSpec {
	noise := tc.Noise
	ref := tc.GrpcResp.Timestamp
	if ref.IsZero() && tc.Created > 0 {
		ref = time.Unix(tc.Created, 0)
	}
	if ref.IsZero() {
		ref = time.Now()
	}
	if keys, nonTimeJSONPaths := grpcMatcher.TimeShapedNoiseWithContextAt(tc.GrpcResp, ref); len(keys) > 0 {
		noise = mergeUnlearnedWriteTimeNoise(noise, keys, nonTimeJSONPaths, true)
	}
	return models.GrpcSpec{
		Metadata: specMetadata(tc),
		GrpcReq:  tc.GrpcReq,
		GrpcResp: tc.GrpcResp,
		Created:  tc.Created,
		AppPort:  tc.AppPort,
		// The recorded call's client (recorded only: replay does not read it yet).
		ClientAddr: tc.ClientAddr,
		Assertions: func() map[models.AssertionType]interface{} {
			a := map[models.AssertionType]interface{}{}
			for k, v := range tc.Assertions {
				a[k] = v
			}
			if len(noise) > 0 {
				a[models.NoiseAssertion] = noise
			} else {
				delete(a, models.NoiseAssertion)
			}
			return a
		}(),
	}
}

// EncodeTestcaseJSON builds a NetworkTrafficDocJSON directly from a TestCase,
// skipping the expensive yaml.Node intermediate that EncodeTestcase goes
// through. Use this on the JSON storage path so the full
//
//	HTTPSchema → yaml bytes → parse → yaml.Node → decode → map[string]any → JSON bytes
//
// chain collapses to:
//
//	HTTPSchema → JSON bytes
//
// which eliminates ~90% of the allocations previously dominated by
// yaml_emitter_emit under load.
func EncodeTestcaseJSON(tc models.TestCase, logger *zap.Logger) (*yaml.NetworkTrafficDocJSON, error) {
	doc := &yaml.NetworkTrafficDocJSON{
		Version:     tc.Version,
		Kind:        tc.Kind,
		Name:        tc.Name,
		LastUpdated: tc.LastUpdated,
		Real:        tc.Real,
		Origin:      tc.Origin.Persisted(),
	}
	switch tc.Kind {
	case models.HTTP:
		// encoding/json has no lossless form for a string that is not UTF-8:
		// it writes U+FFFD for each bad byte and returns no error, so the file
		// would hold another body, and the test fail at replay, unexplained. A
		// file has no reader to ask for a body object, so refuse, as the mock
		// writer does (mockdb). Tagged as this test case's own fault, the
		// recorder skips and counts it and keeps recording. YAML stores such a
		// body as !!binary, and a body saveAssets took out of the document is
		// no longer here.
		if field, ok := firstNonUTF8Body(tc); !ok {
			err := fmt.Errorf("%w: testdb: %s is not valid UTF-8 and the json format cannot store it losslessly; record with storageFormat yaml to keep binary bodies", models.ErrTestCaseEncode, field)
			// The call by its shape, and the test case by its name where it
			// has one (one being updated): a new one refused here is never
			// given its name, and the next one takes it.
			named := zap.Skip()
			if tc.Name != "" {
				named = zap.String("testcase", tc.Name)
			}
			utils.LogError(logger, err, "refusing to write a binary body as JSON", named,
				zap.Any("metadata", utils.URLLogMeta(string(tc.HTTPReq.Method), tc.HTTPReq.URL)),
				zap.String("next_step", "set storageFormat to yaml; the yaml encoder stores binary bodies as !!binary without loss"))
			return nil, err
		}
		doc.Curl = tc.Curl
		specBytes, err := json.Marshal(buildHTTPSchema(tc, logger))
		if err != nil {
			utils.LogError(logger, err, "failed to marshal HTTPSchema to JSON")
			return nil, err
		}
		doc.Spec = specBytes
	case models.GRPC_EXPORT:
		specBytes, err := json.Marshal(buildGrpcSpec(tc))
		if err != nil {
			utils.LogError(logger, err, "failed to marshal GrpcSpec to JSON")
			return nil, err
		}
		doc.Spec = specBytes
	default:
		utils.LogError(logger, nil, "invalid testcase kind for JSON encoding")
		return nil, errors.New("type of testcases is invalid")
	}
	return doc, nil
}

// firstNonUTF8Body reports whether both HTTP bodies of tc are valid UTF-8,
// naming the first that is not.
func firstNonUTF8Body(tc models.TestCase) (string, bool) {
	if !utf8.ValidString(tc.HTTPReq.Body) {
		return "the request body", false
	}
	if !utf8.ValidString(tc.HTTPResp.Body) {
		return "the response body", false
	}
	return "", true
}

func EncodeTestcase(tc models.TestCase, logger *zap.Logger) (*yaml.NetworkTrafficDoc, error) {
	logger.Debug("Starting test case encoding",
		zap.String("kind", string(tc.Kind)),
		zap.String("name", tc.Name))

	doc := &yaml.NetworkTrafficDoc{
		Version:     tc.Version,
		Kind:        tc.Kind,
		Name:        tc.Name,
		LastUpdated: tc.LastUpdated,
		Real:        tc.Real,
		Origin:      tc.Origin.Persisted(),
	}

	switch tc.Kind {
	case models.HTTP:
		logger.Debug("Encoding HTTP test case")
		doc.Curl = tc.Curl

		httpSchema := buildHTTPSchema(tc, logger)
		err := yaml.EncodeNode(&doc.Spec, httpSchema)
		if err != nil {
			utils.LogError(logger, err, "failed to encode testcase into a yaml doc")
			return nil, err
		}
	case models.GRPC_EXPORT:
		logger.Debug("Encoding gRPC test case")

		grpcSpec := buildGrpcSpec(tc)

		logger.Debug("gRPC schema created",
			// How many headers, never their values: gRPC metadata carries
			// the call's credentials (authorization).
			zap.Int("request_headers", len(grpcSpec.GrpcReq.Headers.PseudoHeaders)+len(grpcSpec.GrpcReq.Headers.OrdinaryHeaders)),
			zap.Int("response_headers", len(grpcSpec.GrpcResp.Headers.PseudoHeaders)+len(grpcSpec.GrpcResp.Headers.OrdinaryHeaders)),
			zap.Int("request_body_length", len(grpcSpec.GrpcReq.Body.DecodedData)),
			zap.Int("response_body_length", len(grpcSpec.GrpcResp.Body.DecodedData)))

		// Create a new YAML node and encode the gRPC schema
		var node yamlLib.Node
		err := yaml.EncodeNode(&node, grpcSpec)
		if err != nil {
			utils.LogError(logger, err, "failed to encode gRPC schema to YAML node")
			return nil, err
		}

		// Set the node as the spec
		doc.Spec = node
		logger.Debug("Successfully encoded gRPC test case")
	default:
		utils.LogError(logger, nil, "failed to marshal the testcase into yaml due to invalid kind of testcase")
		return nil, errors.New("type of testcases is invalid")
	}
	return doc, nil
}

func ContainsMatchingURL(urlMethods []string, urlStr string, requestURL string, requestMethod models.Method) (bool, error) {
	urlMatched := false
	parsedURL, err := url.Parse(requestURL)
	if err != nil {
		return false, err
	}

	// Check for URL path and method
	regex, err := regexp.Compile(urlStr)
	if err != nil {
		return false, err
	}

	urlMatch := regex.MatchString(parsedURL.Path)

	if urlMatch && len(urlStr) != 0 {
		urlMatched = true
	}

	if len(urlMethods) != 0 && urlMatched {
		urlMatched = false
		for _, method := range urlMethods {
			if string(method) == string(requestMethod) {
				urlMatched = true
			}
		}
	}

	return urlMatched, nil
}

func HasBannedHeaders(object map[string]string, bannedHeaders map[string]string) (bool, error) {
	for headerName, headerNameValue := range object {
		for bannedHeaderName, bannedHeaderValue := range bannedHeaders {
			regex, err := regexp.Compile(headerName)
			if err != nil {
				return false, err
			}

			headerNameMatch := regex.MatchString(bannedHeaderName)
			regex, err = regexp.Compile(bannedHeaderValue)
			if err != nil {
				return false, err
			}
			headerValueMatch := regex.MatchString(headerNameValue)
			if headerNameMatch && headerValueMatch {
				return true, nil
			}
		}
	}
	return false, nil
}

func Decode(yamlTestcase *yaml.NetworkTrafficDoc, logger *zap.Logger) (*models.TestCase, error) {
	tc := &models.TestCase{
		Version:     yamlTestcase.Version,
		Kind:        yamlTestcase.Kind,
		Name:        yamlTestcase.Name,
		Curl:        yamlTestcase.Curl,
		LastUpdated: yamlTestcase.LastUpdated,
		Noise:       make(map[string][]string),
		Assertions:  make(map[models.AssertionType]interface{}),
		// The clock its window start is on: read whatever the
		// switch, so a rewrite of the case (templatize, normalize, an
		// update) keeps it; only exact serving uses it.
		Origin: yamlTestcase.Origin,
	}
	tc.Real = yamlTestcase.Real

	switch tc.Kind {
	case models.HTTP:

		var httpSpec models.HTTPSchema
		if err := yamlTestcase.Spec.Decode(&httpSpec); err != nil {
			utils.LogError(logger, err, "failed to decode HTTP JSON spec")
			return nil, err
		}
		pkg.NormalizeLegacyZstdReq(logger, &httpSpec.Request)
		pkg.NormalizeLegacyZstdResp(logger, &httpSpec.Response)
		tc.Created = httpSpec.Created
		tc.HTTPReq = httpSpec.Request
		tc.HTTPResp = httpSpec.Response
		readSpecMetadata(tc, httpSpec.Metadata)
		tc.AppPort = httpSpec.AppPort
		tc.ClientAddr = httpSpec.ClientAddr

		// single map-based loop for all assertions
		for key, raw := range httpSpec.Assertions {
			tc.Assertions[key] = raw
			if key == models.NoiseAssertion {
				noiseMap, ok := raw.(map[models.AssertionType]interface{})
				if !ok {
					logger.Debug("noise assertion not in expected map[AssertionType]interface{}", zap.Any("raw", raw))
					continue
				}
				for kt, inner := range noiseMap {
					field := string(kt)
					// initialize slice
					tc.Noise[field] = []string{}
					arr, ok := inner.([]interface{})
					if !ok {
						continue
					}
					for _, item := range arr {
						if s, ok2 := item.(string); ok2 && s != "" {
							tc.Noise[field] = append(tc.Noise[field], s)
						}
					}
				}
			}
		}

	case models.GRPC_EXPORT:
		var grpcSpec models.GrpcSpec
		if err := yamlTestcase.Spec.Decode(&grpcSpec); err != nil {
			utils.LogError(logger, err, "failed to decode gRPC spec")
			return nil, err
		}
		tc.Created = grpcSpec.Created
		tc.GrpcReq = grpcSpec.GrpcReq
		tc.GrpcResp = grpcSpec.GrpcResp
		tc.AppPort = grpcSpec.AppPort
		tc.ClientAddr = grpcSpec.ClientAddr
		readSpecMetadata(tc, grpcSpec.Metadata)

		for key, raw := range grpcSpec.Assertions {
			tc.Assertions[key] = raw
			if key == models.NoiseAssertion {
				noiseMap, ok := raw.(map[models.AssertionType]interface{})
				if !ok {
					logger.Debug("noise assertion not in expected map[AssertionType]interface{}", zap.Any("raw", raw))
					continue
				}
				for kt, inner := range noiseMap {
					field := string(kt)
					tc.Noise[field] = []string{}
					arr, ok := inner.([]interface{})
					if !ok {
						continue
					}
					for _, item := range arr {
						if s, ok2 := item.(string); ok2 && s != "" {
							tc.Noise[field] = append(tc.Noise[field], s)
						}
					}
				}
			}
		}

	default:
		utils.LogError(logger, nil, "invalid testcase kind", zap.String("kind", string(tc.Kind)))
		return nil, errors.New("invalid testcase kind")
	}

	return tc, nil
}

// DecodeJSON is the JSON-native companion to Decode: it unmarshals a
// NetworkTrafficDocJSON whose Spec is a json.RawMessage directly into a
// TestCase, without going through yaml.Node.Decode.
//
// It reproduces the noise-assertion expansion that Decode does on the YAML
// path so tc.Noise stays populated identically regardless of format.
func DecodeJSON(doc *yaml.NetworkTrafficDocJSON, logger *zap.Logger) (*models.TestCase, error) {
	tc := &models.TestCase{
		Version:     doc.Version,
		Kind:        doc.Kind,
		Name:        doc.Name,
		Curl:        doc.Curl,
		LastUpdated: doc.LastUpdated,
		Noise:       make(map[string][]string),
		Assertions:  make(map[models.AssertionType]interface{}),
		Origin:      doc.Origin, // As Decode reads it: whatever
	}
	tc.Real = doc.Real

	switch tc.Kind {
	case models.HTTP:
		var httpSpec models.HTTPSchema
		if err := json.Unmarshal(doc.Spec, &httpSpec); err != nil {
			utils.LogError(logger, err, "failed to decode HTTP JSON spec")
			return nil, err
		}
		pkg.NormalizeLegacyZstdReq(logger, &httpSpec.Request)
		pkg.NormalizeLegacyZstdResp(logger, &httpSpec.Response)
		tc.Created = httpSpec.Created
		tc.HTTPReq = httpSpec.Request
		tc.HTTPResp = httpSpec.Response
		readSpecMetadata(tc, httpSpec.Metadata)
		tc.AppPort = httpSpec.AppPort
		tc.ClientAddr = httpSpec.ClientAddr
		expandAssertionsJSON(tc, httpSpec.Assertions)

	case models.GRPC_EXPORT:
		var grpcSpec models.GrpcSpec
		if err := json.Unmarshal(doc.Spec, &grpcSpec); err != nil {
			utils.LogError(logger, err, "failed to decode gRPC JSON spec")
			return nil, err
		}
		tc.Created = grpcSpec.Created
		tc.GrpcReq = grpcSpec.GrpcReq
		tc.GrpcResp = grpcSpec.GrpcResp
		tc.AppPort = grpcSpec.AppPort
		tc.ClientAddr = grpcSpec.ClientAddr
		readSpecMetadata(tc, grpcSpec.Metadata)
		expandAssertionsJSON(tc, grpcSpec.Assertions)

	default:
		utils.LogError(logger, nil, "invalid testcase kind", zap.String("kind", string(tc.Kind)))
		return nil, errors.New("invalid testcase kind")
	}

	return tc, nil
}

// expandAssertionsJSON mirrors the nested-noise-map flattening that Decode
// performs on the YAML path, but without relying on yaml.Node decoding.
// The noise assertion on the JSON wire arrives as map[string]interface{}
// (because encoding/json keys are always strings) rather than
// map[models.AssertionType]interface{}; we handle both shapes.
func expandAssertionsJSON(tc *models.TestCase, assertions map[models.AssertionType]interface{}) {
	for key, raw := range assertions {
		tc.Assertions[key] = raw
		if key != models.NoiseAssertion {
			continue
		}
		// Walk whichever map shape the unmarshaler produced.
		walk := func(field string, inner interface{}) {
			tc.Noise[field] = []string{}
			switch arr := inner.(type) {
			case []interface{}:
				for _, item := range arr {
					if s, ok2 := item.(string); ok2 && s != "" {
						tc.Noise[field] = append(tc.Noise[field], s)
					}
				}
			case []string:
				// Given in Go, not read from a file.
				for _, s := range arr {
					if s != "" {
						tc.Noise[field] = append(tc.Noise[field], s)
					}
				}
			}
		}
		switch noiseMap := raw.(type) {
		case map[models.AssertionType]interface{}:
			for kt, inner := range noiseMap {
				walk(string(kt), inner)
			}
		case map[string]interface{}:
			for kt, inner := range noiseMap {
				walk(kt, inner)
			}
		case map[string][]string:
			// Given in Go (UpdateAssertions' caller), not read from a file.
			for kt, inner := range noiseMap {
				tc.Noise[kt] = []string{}
				for _, v := range inner {
					if v != "" {
						tc.Noise[kt] = append(tc.Noise[kt], v)
					}
				}
			}
		}
	}
}
