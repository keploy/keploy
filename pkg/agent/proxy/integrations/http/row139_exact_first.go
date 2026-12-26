package http

import (
	"context"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// literalStrictNoiseForRow139 returns a strictNoise that compares every
// request field literally, including fields marked in global noise config or
// per-mock noise (Mock.Noise / MockSpec.ReqBodyNoise).
func literalStrictNoiseForRow139(n strictNoise) strictNoise {
	lit := unmaskedStrictNoise(n)
	lit.body = matcher.NoiseLookup{}
	lit.url = nil
	lit.noiseEngine = nil
	lit.userBodyNoiseRaw = nil
	return lit
}

// isRow139LiteralRecording reports whether m can be indexed and matched by
// literal request equality including marked fields. Unlike
// isExactLiteralRecording, it intentionally includes recordings with per-mock
// noise marks (m.Noise / m.Spec.ReqBodyNoise) so marked fields are compared
// literally first before any marked/changed fit can shift answers.
func isRow139LiteralRecording(m *models.Mock) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	if hasVariables(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
		return false
	}
	r := m.Spec.HTTPReq
	if mockMayHaveMaskedURL(m) || pathHasRedactedSegment(m) ||
		strings.Contains(r.URL, "[REDACTED]") || strings.Contains(r.Body, "[REDACTED]") ||
		learnsURL(m) {
		return false
	}
	return true
}

// isRow139ExactMockEligible reports whether m (an exact literal match found in
// the whole recorded set) may be served on the first pass without ever taking
// a recording from a test that has not begun yet.
func isRow139ExactMockEligible(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil || m.Name == "" || mockDb == nil {
		return false
	}
	if b, ok := mockDb.(integrations.BegunOwnerReader); ok && b.StagedOwnerBegun(m.Name) {
		return true
	}
	if integrations.OutsideUsedBetween(mockDb, m.Name) {
		return true
	}
	if servedTracker := servedInReplayFor(mockDb); servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
		return true
	}
	owner, _ := mockDb.(integrations.TestOwnership)
	if owner != nil {
		if owned, known := owner.OwnedByTest(m); known && owned {
			return false
		}
	}
	windows, _ := mockDb.(integrations.TestWindows)
	if pools, ok := mockDb.(integrations.PoolMembership); ok {
		inPool, known := pools.InPool(m)
		if !known || !inPool {
			return false
		}
		if windows != nil {
			if at := recordedTimestampOf(m); !at.IsZero() {
				if inside, wKnown := windows.InRecordedTestWindow(at); wKnown && inside {
					return false
				}
			}
		}
		return true
	}
	if windows != nil {
		if at := recordedTimestampOf(m); !at.IsZero() {
			if inside, wKnown := windows.InRecordedTestWindow(at); wKnown && !inside {
				return true
			}
		}
	}
	return false
}

// tryServeRow139ExactLiteralFromSet looks up an exact literal recording
// (equal in every field INCLUDING marked noise fields) in the whole recorded
// set via exactSetSnapshot.byExactWithMarks (zero extra full-set scans) before
// any marked or dynamic/changed fit runs.
//
// Invariants:
//   - Never takes a recording from a test that has not begun yet.
//   - Inside an open test without a marked pool fit, applies only to writes
//     (preserving exact GET refusal semantics for another test's read).
//   - If an exact literal recording exists ONLY in an unstarted future test
//     and the open test has no own marked fit (hasOwnMarkedPoolFit == false),
//     returns refuseUnstarted=true so an earlier non-own marked recording
//     cannot steal the call with the wrong answer.
//   - For writes, serves each eligible exact recording at most once unless all
//     matching recordings share a plain identical receipt answer (Row 146).
func (h *HTTP) tryServeRow139ExactLiteralFromSet(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	own func(*models.Mock) bool,
	hadMarkedNonExactPoolFit bool,
	hasOwnMarkedPoolFit bool,
) (served *models.Mock, refuseUnstarted bool, err error) {
	if input == nil || input.url == nil || mockDb == nil || ctx.Err() != nil {
		return nil, false, nil
	}
	outside := isOutsideOpenTestForNoiseLearn(ctx, mockDb)
	isRead := input.method == "GET" || input.method == "HEAD"
	if !outside && isRead && !hadMarkedNonExactPoolFit {
		return nil, false, nil
	}

	lit := literalStrictNoiseForRow139(n)
	routeKey := input.method + "\x00" + normalizeExactPath(input.url.Path)

	var matched []*models.Mock
	seenMock := make(map[string]struct{}, 4)
	consider := func(m *models.Mock) {
		if !isRow139LiteralRecording(m) || m.Name == "" || string(m.Spec.HTTPReq.Method) != input.method {
			return
		}
		if _, dup := seenMock[m.Name]; dup {
			return
		}
		if !sameDestination(live, recordedDestination(m)) {
			return
		}
		if !strictFitsMock(ctx, input, live, m, lit) {
			return
		}
		seenMock[m.Name] = struct{}{}
		matched = append(matched, m)
	}

	if _, snap, ok := h.getOrBuildExactSetSnapshotForNoise(mockDb, lit, ""); ok && snap != nil {
		if snap.readErr != nil || (isRead && snap.allRangeErr != nil) {
			return nil, false, nil
		}
		wantNames := make(map[string]struct{}, 2)
		if fp, fpOK := input.cachedExactFingerprint(lit); fpOK {
			for _, name := range snap.byExactWithMarks[fp] {
				if name != "" {
					wantNames[name] = struct{}{}
				}
			}
		}
		for _, name := range snap.fallbackWithMarksByRoute[routeKey] {
			if name != "" {
				wantNames[name] = struct{}{}
			}
		}
		if len(wantNames) == 0 {
			return nil, false, nil
		}

		remaining := make(map[string]struct{}, len(wantNames))
		for name := range wantNames {
			remaining[name] = struct{}{}
		}
		target := strings.Join(input.header.Values(amzTargetHeader), ",")
		reqKeys := RequestKeysOf(input.method, input.url.Path, target, lit.loose())

		if len(remaining) > 0 {
			if set, okCC := integrations.ColdCacheReadPool(mockDb, models.HTTP, reqKeys); okCC && len(set.Candidates) > 0 {
				set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
					if ctx.Err() != nil {
						return false
					}
					if _, want := remaining[c.Name]; !want {
						return true
					}
					delete(remaining, c.Name)
					if m, loadErr := c.Load(); loadErr == nil && m != nil {
						consider(m)
					}
					return len(remaining) > 0
				})
			}
		}
		if len(remaining) > 0 {
			if r, okR := mockDb.(integrations.StagedRecordingReader); okR {
				_ = r.RangeStagedRecordings(models.HTTP, reqKeys, func(m *models.Mock) bool {
					if ctx.Err() != nil {
						return false
					}
					if m == nil {
						return true
					}
					if _, want := remaining[m.Name]; !want {
						return true
					}
					delete(remaining, m.Name)
					consider(m)
					return len(remaining) > 0
				})
			}
		}
		if len(remaining) > 0 {
			whole, rErr := integrations.RangeRecordedSet(mockDb, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
				if ctx.Err() != nil {
					return false
				}
				if _, want := remaining[name]; !want {
					return true
				}
				delete(remaining, name)
				if m, loadErr := load(); loadErr == nil && m != nil {
					consider(m)
				}
				return len(remaining) > 0
			})
			if rErr == nil && !whole && len(remaining) > 0 {
				_, _ = integrations.RangeAllRecordedSet(mockDb, func(name string, load func() (*models.Mock, error)) bool {
					if ctx.Err() != nil {
						return false
					}
					if _, want := remaining[name]; !want {
						return true
					}
					delete(remaining, name)
					if m, loadErr := load(); loadErr == nil && m != nil {
						consider(m)
					}
					return len(remaining) > 0
				})
			}
		}
	} else {
		// Lightweight mockDb without recorded-set generation tracking (e.g. unit stubs).
		whole, rErr := integrations.RangeRecordedSet(mockDb, models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
			if ctx.Err() != nil {
				return false
			}
			if m, loadErr := load(); loadErr == nil && m != nil {
				consider(m)
			}
			return true
		})
		if rErr == nil && !whole {
			wholeAll, allErr := integrations.RangeAllRecordedSet(mockDb, func(_ string, load func() (*models.Mock, error)) bool {
				if ctx.Err() != nil {
					return false
				}
				if m, loadErr := load(); loadErr == nil && m != nil {
					consider(m)
				}
				return true
			})
			if allErr == nil && !wholeAll {
				for _, m := range stagedOf(mockDb) {
					consider(m)
				}
			}
		}
	}

	if len(matched) == 0 {
		return nil, false, nil
	}

	sort.SliceStable(matched, func(i, j int) bool {
		return recordedBefore(matched[i], matched[j])
	})

	var eligible []*models.Mock
	sawUnstarted := false
	for _, m := range matched {
		if !outside && own != nil && own(m) {
			// An own recording already left pool because it was consumed in
			// this open test; do not re-serve it as a cross-test late call.
			continue
		}
		if isRow139ExactMockEligible(mockDb, m) {
			eligible = append(eligible, m)
		} else {
			sawUnstarted = true
		}
	}

	if len(eligible) == 0 {
		if sawUnstarted && hadMarkedNonExactPoolFit && !hasOwnMarkedPoolFit {
			return nil, true, nil
		}
		return nil, false, nil
	}

	servedTracker := servedInReplayFor(mockDb)
	tr := h.oneLoginCITrackerFor(mockDb)
	isReadOnly := isRead || isReadOnlyHTTPMock(eligible[0])

	var picked *models.Mock
	if isReadOnly {
		picked = h.ruleAPickWithNonConsumingMark(mockDb, eligible)
	} else {
		for _, m := range eligible {
			if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
				continue
			}
			if tr != nil && tr.wasRuleAServed(m.Name) {
				continue
			}
			picked = m
			break
		}
		if picked == nil {
			if outside && outsideWritePoolHasPlainReceiptAnswer(eligible) {
				picked = eligible[len(eligible)-1]
			} else {
				// All eligible exact write recordings were already served:
				// do not let a marked fit steal this call with another ID.
				if hadMarkedNonExactPoolFit && !hasOwnMarkedPoolFit {
					return nil, true, nil
				}
				return nil, false, nil
			}
		}
	}

	if picked == nil {
		return nil, false, nil
	}
	loaded, loadErr := withResponse(picked)
	if loadErr != nil || loaded == nil || loaded.Spec.HTTPResp == nil {
		return nil, false, loadErr
	}
	if tr != nil {
		tr.markRuleAServed(picked.Name)
	}
	if servedTracker != nil {
		servedTracker.recordServedWithDateSig(picked.Name, liveReadDateSignature(input))
	}
	return loaded, false, nil
}
