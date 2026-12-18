package http

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// MatchSchema checks if the actual response matches the expected response schema.
//
// Of opts it honours WithoutPassLine: a test case the caller has already
// failed on its own (a template variable's place) prints no pass line when
// its schema matches.
func MatchSchema(tc *models.TestCase, actualResponse *models.HTTPResp, logger *zap.Logger, opts ...MatchOption) (bool, *models.Result) {
	// If the response body was skipped during recording (>1MB), compute body size comparison
	// and clear the actual body so the normal comparison runs (empty vs empty).
	var bodySizeResult models.IntResult
	if tc.HTTPResp.BodySkipped {
		actualBodySize := int64(len(actualResponse.BodyText()))
		bodySizeMatch := tc.HTTPResp.BodySize == actualBodySize

		logger.Info("response body was greater than 1MB during recording, comparing body size",
			zap.String("testcase", tc.Name),
			zap.Int64("expected_size", tc.HTTPResp.BodySize),
			zap.Int64("actual_size", actualBodySize),
			zap.Bool("size_match", bodySizeMatch))

		// Its size, never the body: it is the app's answer, a token or a
		// user's data among it.
		logger.Debug("actual response body (skipped during recording)",
			zap.String("testcase", tc.Name),
			zap.Int("body_bytes", len(actualResponse.BodyText())))

		bodySizeResult = models.IntResult{
			Normal:   bodySizeMatch,
			Expected: int(tc.HTTPResp.BodySize),
			Actual:   int(actualBodySize),
		}

		// Clear actual body so body comparison below runs as empty vs empty
		actualResponse.SetBody("")
	}

	pass := true
	expBody := tc.HTTPResp.BodyText()
	actBody := actualResponse.BodyText()
	undecodedBody := tc.HTTPResp.BodyUndecoded || actualResponse.BodyUndecoded
	expDisplay := expBody
	if tc.HTTPResp.BodyUndecoded {
		expDisplay = base64.StdEncoding.EncodeToString(tc.HTTPResp.BodyRaw)
	}
	actDisplay := actBody
	if actualResponse.BodyUndecoded {
		actDisplay = base64.StdEncoding.EncodeToString(actualResponse.BodyRaw)
	}

	result := &models.Result{
		StatusCode: models.IntResult{
			Normal:   false,
			Expected: tc.HTTPResp.StatusCode,
			Actual:   actualResponse.StatusCode,
		},
		BodyResult: []models.BodyResult{{
			Normal:   false,
			Expected: expDisplay,
			Actual:   actDisplay,
		}},
		BodySizeResult: bodySizeResult,
	}

	// If body size comparison failed, mark pass as false
	if tc.HTTPResp.BodySkipped && !bodySizeResult.Normal {
		pass = false
	}

	// Status Code Match
	if tc.HTTPResp.StatusCode == actualResponse.StatusCode {
		result.StatusCode.Normal = true
	} else {
		pass = false
	}

	var schemaErrors []matcher.SchemaError

	if undecodedBody {
		result.BodyResult[0].Type = models.Binary
		bodyMatch := tc.HTTPResp.BodyUndecoded == actualResponse.BodyUndecoded &&
			bytes.Equal(tc.HTTPResp.EffectiveBodyBytes(), actualResponse.EffectiveBodyBytes())
		result.BodyResult[0].Normal = bodyMatch
		if !bodyMatch {
			pass = false
			schemaErrors = append(schemaErrors, matcher.SchemaError{
				Reason: "Body mismatch (undecoded binary)",
			})
		}
	} else {
		// Body Schema Match
		var expObj, actObj interface{}
		errExp := json.Unmarshal([]byte(expBody), &expObj)
		errAct := json.Unmarshal([]byte(actBody), &actObj)

		if errExp == nil && errAct == nil {
			result.BodyResult[0].Type = models.JSON
			schemaErrors = schemaMatchRecursive(expObj, actObj, "body", logger)
			if len(schemaErrors) > 0 {
				pass = false
			}
			result.BodyResult[0].Normal = len(schemaErrors) == 0
		} else {
			if (errExp == nil) != (errAct == nil) {
				pass = false
				result.BodyResult[0].Normal = false
				schemaErrors = append(schemaErrors, matcher.SchemaError{
					Reason: "One of the body is json and other is not",
				})
			} else {
				// Both non-JSON: fallback to strict equality.
				bodyMatch := expBody == actBody
				result.BodyResult[0].Normal = bodyMatch
				if !bodyMatch {
					pass = false
					schemaErrors = append(schemaErrors, matcher.SchemaError{
						Reason: "Body mismatch (non-JSON)",
					})
				}
			}
		}
	}

	// Header existence check runs BEFORE the pass/fail print block so that:
	// (a) the banner reflects the final result,
	// (b) result.HeadersResult is populated for the report YAML, and
	// (c) missing headers are surfaced in the diff printer output.
	for k, v := range tc.HTTPResp.Header {
		actualVal, ok := actualResponse.Header[k]
		var actualVals []string
		if ok {
			actualVals = []string{actualVal}
		}
		result.HeadersResult = append(result.HeadersResult, models.HeaderResult{
			Normal:   ok,
			Expected: models.Header{Key: k, Value: []string{v}},
			Actual:   models.Header{Key: k, Value: actualVals},
		})
		if !ok {
			pass = false
			schemaErrors = append(schemaErrors, matcher.SchemaError{
				Reason:   fmt.Sprintf("missing header %q in response", k),
				Expected: k,
				Actual:   "(missing)",
			})
		}
	}

	// Logging similar to Match() in match.go
	if !pass {
		var mo matchOptions
		for _, o := range opts {
			o(&mo)
		}
		printer := matcher.NewSchemaDiffPrinterOut(mo.console, tc.Name)
		for _, err := range schemaErrors {
			printer.PushError(err.Reason, err.Expected, err.Actual)
		}
		if err := printer.Render(); err != nil {
			utils.LogError(logger, err, "failed to print schema diffs")
		}
	} else {
		PrintPassLine(tc, logger, opts...)
	}

	return pass, result
}

func schemaMatchRecursive(expected, actual interface{}, path string, logger *zap.Logger) []matcher.SchemaError {
	var errors []matcher.SchemaError

	// Handle Nil Cases
	if expected == nil {
		if actual == nil {
			return errors
		}
		errors = append(errors, matcher.SchemaError{
			Reason:   fmt.Sprintf("mismatch at %s", path),
			Expected: "nil",
			Actual:   fmt.Sprintf("%T", actual),
		})
		return errors
	}

	if actual == nil {
		errors = append(errors, matcher.SchemaError{
			Reason:   fmt.Sprintf("mismatch at %s", path),
			Expected: fmt.Sprintf("%T", expected),
			Actual:   "nil",
		})
		return errors
	}

	expType := reflect.TypeOf(expected)
	actType := reflect.TypeOf(actual)

	// Type Check with Numeric Compatibility
	if expType != actType {
		if !isNumeric(expType.Kind()) || !isNumeric(actType.Kind()) {
			errors = append(errors, matcher.SchemaError{
				Reason:   fmt.Sprintf("type mismatch at %s", path),
				Expected: fmt.Sprintf("%T", expected),
				Actual:   fmt.Sprintf("%T", actual),
			})
			return errors
		}
	}

	// Recursive Check
	expKind := expType.Kind()

	// If expected was an interface, get the underlying kind
	if expKind == reflect.Interface {
		expKind = reflect.ValueOf(expected).Elem().Kind()
	}

	switch expKind {
	case reflect.Map:
		expVal := reflect.ValueOf(expected)
		actVal := reflect.ValueOf(actual)

		if actVal.Kind() != reflect.Map {
			errors = append(errors, matcher.SchemaError{
				Reason:   fmt.Sprintf("type mismatch at %s", path),
				Expected: "Map",
				Actual:   fmt.Sprintf("%v", actVal.Kind()),
			})
			return errors
		}

		// Iterate over EXPECTED keys
		for _, key := range expVal.MapKeys() {
			actValue := actVal.MapIndex(key)

			// Construct new path
			newPath := fmt.Sprintf("%s.%v", path, key)
			if path == "" {
				newPath = fmt.Sprintf("%v", key)
			}

			if !actValue.IsValid() {
				errors = append(errors, matcher.SchemaError{
					Reason:   fmt.Sprintf("missing key at %s", path),
					Expected: fmt.Sprintf("%v", key),
					Actual:   "(missing)",
				})
				continue
			}

			// Recursion - Collect errors from children
			childErrors := schemaMatchRecursive(expVal.MapIndex(key).Interface(), actValue.Interface(), newPath, logger)
			errors = append(errors, childErrors...)
		}

	case reflect.Slice, reflect.Array:
		expSlice := reflect.ValueOf(expected)
		actSlice := reflect.ValueOf(actual)

		minLen := min(actSlice.Len(), expSlice.Len())

		for i := 0; i < minLen; i++ {
			vExp := expSlice.Index(i).Interface()
			vAct := actSlice.Index(i).Interface()
			newPath := fmt.Sprintf("%s[%d]", path, i)

			childErrors := schemaMatchRecursive(vExp, vAct, newPath, logger)
			errors = append(errors, childErrors...)
		}

	default:
		// Primitives - already checked types above
		return errors
	}

	return errors
}

// Helper to handle Go's strict types vs JSON loose numbers
func isNumeric(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}
