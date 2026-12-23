package http

import (
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	matcherUtils "go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

func httpExpRef(tc *models.TestCase) time.Time {
	expRef := tc.HTTPResp.Timestamp
	if expRef.IsZero() && tc.Created > 0 {
		expRef = time.Unix(tc.Created, 0)
	}
	return expRef
}

// addUnlearnedTimeShapedNoise returns bodyNoise (lazily cloned) augmented with
// ExactKey match-time entries for HTTP JSON response body leaves whose recorded
// and live values ALL read as times (pkg.IsTimeAt / pkg.IsTime) and differ,
// ONLY when the recording has no existing/learned noise entry covering that
// path (Case 37n).
//
// Headers are handled separately on res.HeadersResult by exact header key
// (forgiveUnlearnedTimeHeaders) so seeding "Date" into headerNoise can never
// substring-match lookalike headers like "X-Candidate-Id".
func addUnlearnedTimeShapedNoise(
	tc *models.TestCase,
	actual *models.HTTPResp,
	bodyNoise map[string][]string,
	ignoreOrdering bool,
	compareJSONBody bool,
) map[string][]string {
	if tc == nil || actual == nil || !compareJSONBody {
		return bodyNoise
	}
	return matcherUtils.AddUnlearnedJSONTimeNoise(tc.HTTPResp.Body, actual.Body, httpExpRef(tc), bodyNoise, ignoreOrdering)
}

// isUnlearnedPlainTimeBody reports whether a non-JSON plain-text HTTP body
// carries time-shaped values on both recorded and live sides with no existing
// body noise constraint (Case 37n).
func isUnlearnedPlainTimeBody(tc *models.TestCase, actual *models.HTTPResp, bodyNoise map[string][]string) bool {
	if tc == nil || actual == nil || len(bodyNoise) > 0 {
		return false
	}
	return pkg.IsTimeAt(tc.HTTPResp.Body, httpExpRef(tc)) && pkg.IsTime(actual.Body)
}

// forgiveUnlearnedTimeHeaders forgives VALUE drift on HTTP response headers
// whose recorded and live values BOTH read as times when no explicit/learned
// header noise pattern constrains that header (Case 37n). Applied directly on
// res.HeadersResult by exact header row so a "Date" header never swallows
// lookalike headers such as "X-Candidate-Id" via SubstringKeyMatch.
func forgiveUnlearnedTimeHeaders(tc *models.TestCase, res *models.Result, headerNoise map[string][]string) {
	if tc == nil || res == nil {
		return
	}
	expRef := httpExpRef(tc)
	for i := range res.HeadersResult {
		hr := &res.HeadersResult[i]
		if hr.Normal || hr.Expected.Value == nil || hr.Actual.Value == nil {
			continue
		}
		name := hr.Expected.Key
		if name == "" {
			name = hr.Actual.Key
		}
		if models.IsProtectedHeader(name) {
			continue
		}
		if matcherUtils.HeaderNoiseHasPattern(headerNoise, name) {
			continue
		}
		expVal := strings.Join(hr.Expected.Value, ", ")
		actVal := strings.Join(hr.Actual.Value, ", ")
		if pkg.IsTimeAt(expVal, expRef) && pkg.IsTime(actVal) {
			hr.Normal = true
		}
	}
}
