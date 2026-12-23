package replay

import (
	"context"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// LearnResponseNoise inspects the ephemeral report produced by keploy record's
// post-record learn round for testRunID and persists dynamic HTTP response body
// and header noise paths onto the matching recorded test cases.
//
// Only failed HTTP test cases whose response status code matched
// (StatusCode.Normal && StatusCode.Expected > 0) are eligible: an error
// response (for example 200 -> 500 or 200 -> 409) never teaches response noise.
// JSON body differences are walked by matcher.BodyNoiseFromJSONDiff with the
// replay's configured ignoreOrdering (r.responseIgnoreOrdering()), collapsing
// UUID/ID-keyed maps into "{id}" patterns while skipping ambiguous diffs.
func (r *Replayer) LearnResponseNoise(ctx context.Context, testRunID string, testSetIDs []string) error {
	if r == nil || r.reportDB == nil || r.testDB == nil || testRunID == "" || len(testSetIDs) == 0 {
		return nil
	}
	for _, testSetID := range testSetIDs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rep, err := r.reportDB.GetReport(ctx, testRunID, testSetID)
		if err != nil || rep == nil || len(rep.Tests) == 0 {
			continue
		}
		tcs, err := r.testDB.GetTestCases(ctx, testSetID)
		if err != nil || len(tcs) == 0 {
			continue
		}
		byName := make(map[string]*models.TestCase, len(tcs))
		for _, tc := range tcs {
			if tc != nil {
				byName[tc.Name] = tc
			}
		}
		for _, tr := range rep.Tests {
			if tr.Status != models.TestStatusFailed || tr.Kind != models.HTTP {
				continue
			}
			// Never learn response noise from a test whose status code changed
			// (or failed with no HTTP status code).
			if !tr.Result.StatusCode.Normal || tr.Result.StatusCode.Expected <= 0 {
				continue
			}
			tc := byName[tr.TestCaseID]
			if tc == nil {
				continue
			}
			ignoreOrdering := true
			if r.config != nil {
				ignoreOrdering = r.responseIgnoreOrdering()
			}
			added := learnResponseNoiseForTest(tr, tc, ignoreOrdering)
			if len(added) == 0 {
				continue
			}
			if err := r.testDB.UpdateTestCase(ctx, tc, testSetID, false); err != nil {
				r.logger.Warn("failed to persist learned response noise onto test case",
					zap.String("testSetID", testSetID),
					zap.String("testCaseID", tc.Name),
					zap.Strings("addedNoise", added),
					zap.Error(err))
				continue
			}
			r.logger.Info("learned dynamic response fields during post-record learn round",
				zap.String("testSetID", testSetID),
				zap.String("testCaseID", tc.Name),
				zap.Strings("noise", added))
		}
	}
	return nil
}

// learnResponseNoiseForTest computes any newly learned body and header noise
// keys from tr and merges them into tc.Noise. It returns the sorted list of
// keys added (nil if nothing new was learned).
func learnResponseNoiseForTest(tr models.TestResult, tc *models.TestCase, ignoreOrdering bool) []string {
	existingBody := make(map[string][]string)
	existingHeaders := make(map[string]struct{})
	for k, v := range tc.Noise {
		if strings.HasPrefix(k, "body.") {
			existingBody[strings.TrimPrefix(k, "body.")] = v
		} else if strings.HasPrefix(k, "header.") {
			existingHeaders[strings.ToLower(strings.TrimPrefix(k, "header."))] = struct{}{}
		}
	}
	var added []string
	addKey := func(key string) {
		if tc.Noise == nil {
			tc.Noise = make(map[string][]string)
		}
		if _, exists := tc.Noise[key]; exists {
			return
		}
		tc.Noise[key] = []string{}
		added = append(added, key)
	}

	for _, b := range tr.Result.BodyResult {
		if b.Normal || b.Type != models.JSON {
			continue
		}
		paths, _ := matcher.BodyNoiseFromJSONDiff(b.Expected, b.Actual, existingBody, ignoreOrdering)
		for _, p := range paths {
			if p == "" {
				continue
			}
			addKey("body." + p)
			existingBody[p] = []string{}
		}
	}

	for _, h := range tr.Result.HeadersResult {
		if h.Normal {
			continue
		}
		key := strings.TrimSpace(h.Expected.Key)
		if key == "" || strings.EqualFold(key, "Content-Length") {
			continue
		}
		// Only learn a header as dynamic when present in both expected and
		// actual responses with a drifted value (not a missing/added header).
		if len(h.Expected.Value) == 0 || len(h.Actual.Value) == 0 {
			continue
		}
		lowerKey := strings.ToLower(key)
		if _, exists := existingHeaders[lowerKey]; exists {
			continue
		}
		existingHeaders[lowerKey] = struct{}{}
		addKey("header." + key)
	}

	sort.Strings(added)
	return added
}
