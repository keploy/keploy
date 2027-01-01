package http

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"go.keploy.io/server/v3/pkg"
	matcher "go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// AbsMatch (Absolute Match) compares two test cases and returns a boolean value indicating whether they are equal or not.
// It also returns a AbsResult object which contains the results of the comparison.
// Parameters: tcs1, tcs2, noiseConfig, ignoreOrdering, logger
// Returns: bool, *models.AbsResult
func AbsMatch(tcs1, tcs2 *models.TestCase, noiseConfig map[string]map[string][]string, ignoreOrdering bool, logger *zap.Logger) (bool, bool, bool, *models.AbsResult) {
	if tcs1 == nil || tcs2 == nil {
		// Which is nil, never the other test case: it holds the recorded
		// headers and bodies, credentials among them. So below: the lines
		// name what differs and its size, never a value.
		logger.Error("test case is nil", zap.Bool("tcs1_nil", tcs1 == nil), zap.Bool("tcs2_nil", tcs2 == nil))
		return false, false, false, nil
	}

	pass := true
	absResult := &models.AbsResult{}

	kindResult := models.StringResult{
		Normal:   true,
		Expected: string(tcs1.Kind),
		Actual:   string(tcs2.Kind),
	}

	nameResult := models.StringResult{
		Normal:   true,
		Expected: tcs1.Name,
		Actual:   tcs2.Name,
	}

	// curlResult := models.StringResult{
	// 	Normal:   true,
	// 	Expected: tcs1.Curl,
	// 	Actual:   tcs2.Curl,
	// }

	//compare kind
	if tcs1.Kind != tcs2.Kind {
		kindResult.Normal = false
		logger.Info("test case kind is not equal", zap.String("tcs1Kind", string(tcs1.Kind)), zap.String("tcs2Kind", string(tcs2.Kind)))
		pass = false
	}

	//compare name (just for debugging)
	if tcs1.Name != tcs2.Name {
		nameResult.Normal = false
		logger.Debug("test case name is not equal", zap.String("tcs1Name", tcs1.Name), zap.String("tcs2Name", tcs2.Name))
	}

	//compare curl
	// ok := CompareCurl(tcs1.Curl, tcs2.Curl, logger)
	// if !ok {
	// 	curlResult.Normal = false
	// 	logger.Info("test case curl is not equal", zap.Any("tcs1Curl", tcs1.Curl), zap.Any("tcs2Curl", tcs2.Curl))
	// 	pass = false
	// }

	//compare http req
	reqPass, reqCompare := CompareHTTPReq(tcs1, tcs2, noiseConfig, ignoreOrdering, logger)
	if !reqPass {
		logger.Info("test case http req is not equal", zap.String("tcs1Name", tcs1.Name), zap.String("tcs2Name", tcs2.Name), zap.Any("tcs1HttpReq", utils.URLLogMeta(string(tcs1.HTTPReq.Method), tcs1.HTTPReq.URL)), zap.Any("tcs2HttpReq", utils.URLLogMeta(string(tcs2.HTTPReq.Method), tcs2.HTTPReq.URL)))
		pass = false
	}

	//compare http resp
	respPass, respCompare := CompareHTTPResp(tcs1, tcs2, noiseConfig, ignoreOrdering, logger)
	if !respPass {
		logger.Info("test case http resp is not equal", zap.Int("tcs1HttpRespStatusCode", tcs1.HTTPResp.StatusCode), zap.Int("tcs2HttpRespStatusCode", tcs2.HTTPResp.StatusCode))
		pass = false
	}

	absResult.Name = nameResult
	absResult.Kind = kindResult
	absResult.Req = reqCompare
	absResult.Resp = respCompare
	// absResult.CurlResult = curlResult

	return pass, reqPass, respPass, absResult
}

// CompareHTTPReq compares two http requests and returns a boolean value indicating whether they are equal or not.
func CompareHTTPReq(tcs1, tcs2 *models.TestCase, _ models.GlobalNoise, ignoreOrdering bool, logger *zap.Logger) (bool, models.ReqCompare) {
	pass := true
	//compare http req
	reqCompare := models.ReqCompare{
		MethodResult: models.StringResult{
			Normal:   true,
			Expected: string(tcs1.HTTPReq.Method),
			Actual:   string(tcs2.HTTPReq.Method),
		},
		URLResult: models.StringResult{
			Normal:   true,
			Expected: tcs1.HTTPReq.URL,
			Actual:   tcs2.HTTPReq.URL,
		},
		URLParamsResult: []models.URLParamsResult{},
		ProtoMajor: models.IntResult{
			Normal:   true,
			Expected: tcs1.HTTPReq.ProtoMajor,
			Actual:   tcs2.HTTPReq.ProtoMajor,
		},
		ProtoMinor: models.IntResult{
			Normal:   true,
			Expected: tcs1.HTTPReq.ProtoMinor,
			Actual:   tcs2.HTTPReq.ProtoMinor,
		},
		HeaderResult: []models.HeaderResult{},
		BodyResult: models.BodyResult{
			Normal:   true,
			Expected: tcs1.HTTPReq.Body,
			Actual:   tcs2.HTTPReq.Body,
		},
	}

	if tcs1.HTTPReq.Method != tcs2.HTTPReq.Method {
		reqCompare.MethodResult.Normal = false
		logger.Debug("test case http req method is not equal", zap.String("tcs1HttpReqMethod", string(tcs1.HTTPReq.Method)), zap.String("tcs2HttpReqMethod", string(tcs2.HTTPReq.Method)))
		pass = false
	}

	if tcs1.HTTPReq.URL != tcs2.HTTPReq.URL {
		reqCompare.URLResult.Normal = false
		logger.Debug("test case http req url is not equal", zap.String("tcs1Name", tcs1.Name), zap.String("tcs2Name", tcs2.Name), zap.Any("tcs1HttpReqURL", utils.URLLogMeta(string(tcs1.HTTPReq.Method), tcs1.HTTPReq.URL)), zap.Any("tcs2HttpReqURL", utils.URLLogMeta(string(tcs2.HTTPReq.Method), tcs2.HTTPReq.URL)))
		pass = false
	}

	if tcs1.HTTPReq.ProtoMajor != tcs2.HTTPReq.ProtoMajor {
		reqCompare.ProtoMajor.Normal = false
		logger.Debug("test case http req proto major is not equal", zap.Int("tcs1HttpReqProtoMajor", tcs1.HTTPReq.ProtoMajor), zap.Int("tcs2HttpReqProtoMajor", tcs2.HTTPReq.ProtoMajor))
		pass = false
	}

	if tcs1.HTTPReq.ProtoMinor != tcs2.HTTPReq.ProtoMinor {
		reqCompare.ProtoMinor.Normal = false
		logger.Debug("test case http req proto minor is not equal", zap.Int("tcs1HttpReqProtoMinor", tcs1.HTTPReq.ProtoMinor), zap.Int("tcs2HttpReqProtoMinor", tcs2.HTTPReq.ProtoMinor))
		pass = false
	}

	//compare url params
	urlParams1 := tcs1.HTTPReq.URLParams
	urlParams2 := tcs2.HTTPReq.URLParams
	if len(urlParams1) == len(urlParams2) {
		ok := CompareURLParams(urlParams1, urlParams2, &reqCompare.URLParamsResult)
		if !ok {
			logger.Debug("test case http req url params are not equal", zap.Strings("tcs1HttpReqURLParams", models.FieldShapes(slices.Sorted(maps.Keys(tcs1.HTTPReq.URLParams)))), zap.Strings("tcs2HttpReqURLParams", models.FieldShapes(slices.Sorted(maps.Keys(tcs2.HTTPReq.URLParams)))))
			pass = false
		}
	} else {
		logger.Debug("test case http req url params are not equal", zap.Strings("tcs1HttpReqURLParams", models.FieldShapes(slices.Sorted(maps.Keys(tcs1.HTTPReq.URLParams)))), zap.Strings("tcs2HttpReqURLParams", models.FieldShapes(slices.Sorted(maps.Keys(tcs2.HTTPReq.URLParams)))))
		pass = false
	}

	reqHeaderNoise := map[string][]string{}
	reqHeaderNoise["keploy-test-id"] = []string{}
	reqHeaderNoise["keploy-test-set-id"] = []string{}
	tcs1.HTTPReq.Header["Keploy-Test-Id"] = "dummyTest"
	tcs1.HTTPReq.Header["Keploy-Test-Set-Id"] = "dummyTestSet"

	// compare http req headers
	ok := matcher.CompareHeaders(pkg.ToHTTPHeader(tcs1.HTTPReq.Header), pkg.ToHTTPHeader(tcs2.HTTPReq.Header), &reqCompare.HeaderResult, reqHeaderNoise)
	if !ok {
		logger.Debug("test case http req headers are not equal", zap.Strings("tcs1HttpReqHeaders", slices.Sorted(maps.Keys(tcs1.HTTPReq.Header))), zap.Strings("tcs2HttpReqHeaders", slices.Sorted(maps.Keys(tcs2.HTTPReq.Header))))
		pass = false
	}

	reqBodyNoise := map[string][]string{}

	// compare http req body
	bodyType1 := models.Plain
	if json.Valid([]byte(tcs1.HTTPReq.Body)) {
		bodyType1 = models.JSON
	}

	bodyType2 := models.Plain
	if json.Valid([]byte(tcs2.HTTPReq.Body)) {
		bodyType2 = models.JSON
	}

	if bodyType1 != bodyType2 {
		logger.Debug("test case http req body type is not equal", zap.String("tcs1HttpReqBodyType", string(bodyType1)), zap.String("tcs2HttpReqBodyType", string(bodyType2)))
		pass = false
		reqCompare.BodyResult.Normal = false
		return pass, reqCompare
	}

	bodyRes := true
	// stores the json body after removing the noise
	cleanExp, cleanAct := tcs1.HTTPReq.Body, tcs2.HTTPReq.Body
	var jsonComparisonResult matcher.JSONComparisonResult
	if bodyType1 == models.JSON {
		//validate the stored json
		validatedJSON, err := matcher.ValidateAndMarshalJSON(logger, &cleanExp, &cleanAct)
		if err != nil {
			logger.Error("failed to validate and marshal json", zap.Error(err))
			reqCompare.BodyResult.Normal = false
			return false, reqCompare
		}
		if validatedJSON.IsIdentical() {
			jsonComparisonResult, err = matcher.JSONDiffWithNoiseControl(validatedJSON, reqBodyNoise, ignoreOrdering, logger)
			exact := jsonComparisonResult.IsExact()
			if err != nil {
				logger.Error("failed to compare json", zap.Error(err))
				reqCompare.BodyResult.Normal = false
				return false, reqCompare
			}

			if !exact {
				pass = false
				bodyRes = false
			}
		} else {
			pass = false
			bodyRes = false
		}

		// debug log for cleanExp and cleanAct
		logger.Debug("compared bodies", zap.Int("expected_bytes", len(cleanExp)), zap.Int("actual_bytes", len(cleanAct)))
	} else {
		if tcs1.HTTPReq.Body != tcs2.HTTPReq.Body {
			pass = false
			bodyRes = false
		}
	}

	if !bodyRes {
		reqCompare.BodyResult.Normal = false
	}

	return pass, reqCompare
}

// CompareHTTPResp compares two http responses and returns a boolean value indicating whether they are equal or not.
func CompareHTTPResp(tcs1, tcs2 *models.TestCase, noiseConfig models.GlobalNoise, ignoreOrdering bool, logger *zap.Logger) (bool, models.RespCompare) {
	pass := true

	// If either response body was skipped during recording (>1MB), compute body size comparison
	// and clear both bodies so the normal comparison runs (empty vs empty).
	var bodySizeResult models.IntResult
	if tcs1.HTTPResp.BodySkipped || tcs2.HTTPResp.BodySkipped {
		// Use BodySize from whichever was skipped; for the non-skipped one, use actual body length
		expectedSize := tcs1.HTTPResp.BodySize
		if !tcs1.HTTPResp.BodySkipped {
			expectedSize = int64(len(tcs1.HTTPResp.BodyText()))
		}
		actualSize := tcs2.HTTPResp.BodySize
		if !tcs2.HTTPResp.BodySkipped {
			actualSize = int64(len(tcs2.HTTPResp.BodyText()))
		}

		logger.Info("response body was greater than 1MB during recording, comparing body size",
			zap.String("tcs1", tcs1.Name),
			zap.String("tcs2", tcs2.Name),
			zap.Int64("expected_size", expectedSize),
			zap.Int64("actual_size", actualSize))

		// Log bodies as debug before clearing
		if !tcs1.HTTPResp.BodySkipped {
			logger.Debug("tcs1 response body (other side was skipped)",
				zap.String("testcase", tcs1.Name),
				zap.Int("body_bytes", len(tcs1.HTTPResp.BodyText())))
		}
		if !tcs2.HTTPResp.BodySkipped {
			logger.Debug("tcs2 response body (other side was skipped)",
				zap.String("testcase", tcs2.Name),
				zap.Int("body_bytes", len(tcs2.HTTPResp.BodyText())))
		}

		bodySizeResult = models.IntResult{
			Normal:   expectedSize == actualSize,
			Expected: int(expectedSize),
			Actual:   int(actualSize),
		}

		if !bodySizeResult.Normal {
			pass = false
		}

		// Clear both bodies so body comparison below runs as empty vs empty
		tcs1.HTTPResp.SetBody("")
		tcs2.HTTPResp.SetBody("")
	}

	expBody, actBody := tcs1.HTTPResp.BodyText(), tcs2.HTTPResp.BodyText()
	//compare http resp
	respCompare := models.RespCompare{
		StatusCode: models.IntResult{
			Normal:   true,
			Expected: tcs1.HTTPResp.StatusCode,
			Actual:   tcs2.HTTPResp.StatusCode,
		},
		HeadersResult: []models.HeaderResult{},
		BodyResult: models.BodyResult{
			Normal:   true,
			Expected: expBody,
			Actual:   actBody,
		},
		BodySizeResult: bodySizeResult,
	}

	if tcs1.HTTPResp.StatusCode != tcs2.HTTPResp.StatusCode {
		respCompare.StatusCode.Normal = false
		logger.Debug("test case http resp status code is not equal", zap.Int("tcs1HttpRespStatusCode", tcs1.HTTPResp.StatusCode), zap.Int("tcs2HttpRespStatusCode", tcs2.HTTPResp.StatusCode))
		pass = false
	}

	//compare the auto added noise in test case
	noise1 := tcs1.Noise
	noise2 := tcs2.Noise
	ok := CompareNoise(noise1, noise2)
	if !ok {
		logger.Debug("test case noise is not equal", zap.Any("tcs1Noise", tcs1.Noise), zap.Any("tcs2Noise", tcs2.Noise))
		logger.Debug("response body and headers can not be compared because noise is not equal")
		pass = false
		respCompare.BodyResult.Normal = false
		return pass, respCompare
	}

	noise := noise1

	// Copy before merging: noiseConfig is the caller's long-lived global map.
	var (
		bodyNoise   = matcher.CloneNoiseMap(noiseConfig["body"])
		headerNoise = matcher.CloneNoiseMap(noiseConfig["header"])
	)

	tcBodyNoise, tcHeaderNoise, skipBody := matcher.SplitNoise(noise, logger)
	for field, regexArr := range tcBodyNoise {
		bodyNoise[field] = regexArr
	}
	for field, regexArr := range tcHeaderNoise {
		headerNoise[field] = regexArr
	}

	// compare http resp headers
	ok = matcher.CompareHeaders(pkg.ToHTTPHeader(tcs1.HTTPResp.Header), pkg.ToHTTPHeader(tcs2.HTTPResp.Header), &respCompare.HeadersResult, headerNoise)
	if !ok {
		logger.Debug("test case http resp headers are not equal", zap.Strings("tcs1HttpRespHeaders", slices.Sorted(maps.Keys(tcs1.HTTPResp.Header))), zap.Strings("tcs2HttpRespHeaders", slices.Sorted(maps.Keys(tcs2.HTTPResp.Header))))
		pass = false
	}

	// compare http resp body
	bodyType1 := models.Plain
	if json.Valid([]byte(expBody)) {
		bodyType1 = models.JSON
	}

	bodyType2 := models.Plain
	if json.Valid([]byte(actBody)) {
		bodyType2 = models.JSON
	}

	if bodyType1 != bodyType2 {
		logger.Debug("test case http resp body type is not equal", zap.String("tcs1HttpRespBodyType", string(bodyType1)), zap.String("tcs2HttpRespBodyType", string(bodyType2)))
		pass = false
		respCompare.BodyResult.Normal = false
		return pass, respCompare
	}

	bodyRes := true

	// stores the json body after removing the noise
	cleanExp, cleanAct := expBody, actBody
	var jsonComparisonResult matcher.JSONComparisonResult
	if !skipBody && bodyType1 == models.JSON {
		//validate the stored json
		validatedJSON, err := matcher.ValidateAndMarshalJSON(logger, &cleanExp, &cleanAct)
		if err != nil {
			logger.Error("failed to validate and marshal json", zap.Error(err))
			respCompare.BodyResult.Normal = false
			return false, respCompare
		}
		if validatedJSON.IsIdentical() {
			jsonComparisonResult, err = matcher.JSONDiffWithNoiseControl(validatedJSON, bodyNoise, ignoreOrdering, logger)
			exact := jsonComparisonResult.IsExact()
			if err != nil {
				logger.Error("failed to compare json", zap.Error(err))
				respCompare.BodyResult.Normal = false
				return false, respCompare
			}
			if !exact {
				pass = false
				bodyRes = false
			}
		} else {
			pass = false
			bodyRes = false
		}

		// debug log for cleanExp and cleanAct
		logger.Debug("compared bodies", zap.Int("expected_bytes", len(cleanExp)), zap.Int("actual_bytes", len(cleanAct)))
	} else {
		if !skipBody && expBody != actBody {
			pass = false
			bodyRes = false
		}
	}

	if !bodyRes {
		respCompare.BodyResult.Normal = false
	}
	return pass, respCompare
}

func CompareURLParams(urlParams1, urlParams2 map[string]string, urlParamsResult *[]models.URLParamsResult) bool {
	pass := true
	for k, v := range urlParams1 {
		if v2, ok := urlParams2[k]; ok {

			if v != v2 {
				pass = false
			}

			*urlParamsResult = append(*urlParamsResult, models.URLParamsResult{
				Normal: v == v2,
				Expected: models.Params{
					Key:   k,
					Value: v,
				},
				Actual: models.Params{
					Key:   k,
					Value: v2,
				},
			})
		} else {
			pass = false
		}
	}
	return pass
}

func CompareNoise(noise1, noise2 map[string][]string) bool {
	pass := true
	for k, v := range noise1 {
		if v2, ok := noise2[k]; ok {
			if len(v) != len(v2) {
				pass = false
			} else {
				for i := 0; i < len(v); i++ {
					if v[i] != v2[i] {
						pass = false
					}
				}
			}
		} else {
			pass = false
		}
	}
	return pass
}

func CompareCurl(curl1, curl2 string, logger *zap.Logger) bool {
	// Parse the values into method, URL, headers, and data
	method1, url1, headers1, data1 := parseCurlString(curl1)
	method2, url2, headers2, data2 := parseCurlString(curl2)

	// Compare method, URL, and data
	if method1 != method2 || url1 != url2 || data1 != data2 {
		return false
	}

	// remove any quotes from the header keys (if any due to parsing issues)
	for k, v := range headers1 {
		delete(headers1, k)
		headers1[strings.Trim(k, "'")] = v
	}
	for k, v := range headers2 {
		delete(headers2, k)
		headers2[strings.Trim(k, "'")] = v
	}

	curlHeaderNoise := map[string][]string{}
	curlHeaderNoise["keploy-test-id"] = []string{}
	curlHeaderNoise["keploy-test-set-id"] = []string{}
	headers1["Keploy-Test-Id"] = "dummyTest"
	headers1["Keploy-Test-Set-Id"] = "dummyTestSet"

	hres := []models.HeaderResult{}
	ok := matcher.CompareHeaders(pkg.ToHTTPHeader(headers1), pkg.ToHTTPHeader(headers2), &hres, curlHeaderNoise)
	if !ok {
		logger.Debug("test case curl headers are not equal", zap.Strings("differing", differingHeaders(hres)))
		return false
	}
	return true
}

func parseCurlString(curlString string) (method, url string, headers map[string]string, data string) {
	lines := strings.Split(curlString, "\\")
	headers = make(map[string]string)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "--request") {
			method = strings.TrimSpace(strings.Split(line, " ")[1])
		} else if strings.HasPrefix(line, "--url") {
			url = strings.TrimSpace(strings.Split(line, " ")[1])
		} else if strings.HasPrefix(line, "--header") {
			headerParts := strings.SplitN(strings.TrimSpace(strings.TrimPrefix(line, "--header")), ":", 2)
			if len(headerParts) == 2 {
				headers[strings.TrimSpace(headerParts[0])] = strings.TrimSpace(headerParts[1])
			}
		} else if strings.HasPrefix(line, "--data") {
			data = strings.TrimSpace(strings.TrimPrefix(line, "--data"))
		}
	}
	return
}

// differingHeaders are the names of the headers hres found different, never
// their values: a header holds a session's cookie, a token.
func differingHeaders(hres []models.HeaderResult) []string {
	var out []string
	for _, h := range hres {
		if !h.Normal {
			out = append(out, h.Expected.Key)
		}
	}
	return out
}
