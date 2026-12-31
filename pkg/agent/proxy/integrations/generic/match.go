package generic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
)

// fuzzyMatch performs a fuzzy matching algorithm to find the best matching mock for the given request.
// It takes a context, a request buffer, and a mock database as input parameters.
// The function iterates over the mocks in the database and applies the fuzzy matching algorithm to find the best match.
// If a match is found, it returns the corresponding response mock and a boolean value indicating success.
// If no match is found, it returns false and a nil response.
// If an error occurs during the matching process, it returns an error.
//
// What it consumes is told to the learn step as served in this connection's
// request (integrations.ServingIn), so a request aloft on another connection
// that reads no recording leaves this one's serve in its order, and with
// what the serve gave the application (stateServed).
//
// Under exact serving (the proven switch) a recording answers only the
// exchange it recorded: one whose every request buffer is the recorded one,
// byte for byte, a buffer the obfuscator redacted included (findExactMatch).
// The closest recording is never served for an exchange that changed, at
// either similarity: that is a miss, which the replay reports as
// keploy/unmocked_call. Calls outside every test (OutsideTestView) run the
// released selection itself (exact = false), decided once at call entry so a
// mid-match view close never reclassifies an in-test call.
// consumeGenericMock settles a matched Generic mock against the store.
// Outside-test pools (OutsideTestPool) can return mocks stored in m.filtered
// (LifetimePerTest) or m.startup, which UpdateUnFilteredMock alone cannot
// consume. Mirrors MySQL's updateMock: try UpdateUnFilteredMock first, then
// DeleteFilteredMock / DeleteStartupMock for single-shot mocks, or
// MarkMockAsUsed for reusable startup mocks under ExactMatching (and under
// ExactServing as fallback) so a valid match neither misses nor spins.
// tryRepeatAnsweredOwnReadBeforeBg repeats an already-answered own read of the
// open test before borrowing a look-alike outside/pause recording.
// Known recorded outside IDs and mismatched dates/weekdays fail dynamic matching
// and fall through to bgUnf so recorded outside rows still resolve normally.
func tryRepeatAnsweredOwnReadBeforeBg(
	ctx context.Context,
	logger *zap.Logger,
	serving integrations.MockMemDb,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	dynBaseOpts dynamicval.Options,
	openOwnGuard *genericOpenOwnGuard,
	bgPool []*models.Mock,
) ([]models.Payload, bool) {
	dynRead, readOut, okRead := findAnsweredOwnDynamicReadMode(ctx, mockDb, reqBuff, dynBaseOpts, logger, true, true)
	if !okRead || dynRead == nil {
		return nil, false
	}
	if openOwnGuard != nil && openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgPool, dynRead) {
		return nil, false
	}
	// own UNUSED recordings precede the list guard, but an
	// already-answered own recording must not repeat for a call carrying a
	// brand-new UUID inside a JSON list (let the list guard judge it).
	if total := totalBytes(reqBuff); total > 0 && total <= maxGenericDynamicValBytes {
		liveRaw := joinChunksBounded(reqBuff, total)
		if genericWriteListHasNewNonDateID(dynRead, liveRaw, dynBaseOpts) {
			return nil, false
		}
	}
	if !genericFinalMayServe(mockDb, dynRead, reqBuff, nil) {
		return nil, false
	}
	responseMock := make([]models.Payload, len(dynRead.Spec.GenericResponses))
	copy(responseMock, dynRead.Spec.GenericResponses)
	responseMock = rewriteAMQP091ResponseChannel(dynRead.Spec.GenericRequests, reqBuff, responseMock)
	markGenericAnswerUsedOnStore(serving, mockDb, dynRead)
	stateServed(ctx, dynRead, reqBuff)
	if len(readOut.bindings) > 0 {
		recordGenericDynamicBindings(mockDb, readOut)
	}
	noteGenericDynamicValServe(logger, mockDb, dynRead.Name, readOut)
	return responseMock, true
}

func consumeGenericMock(serving, mockDb integrations.MockMemDb, matched, updated *models.Mock, useOutsidePool, isAheadCall bool) (consumed bool) {
	if mockDb != nil && !integrations.ExactServing(mockDb) {
		if echo, _, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
			finish := echo.beginNonExactConsume()
			defer func() { finish(consumed) }()
		}
	}
	if serving.UpdateUnFilteredMock(matched, updated) {
		return true
	}
	if !useOutsidePool {
		return false
	}
	if !isAheadCall {
		// Outside-test pool recordings residing in m.filtered or m.startup
		// (where UpdateUnFilteredMock cannot find them), or after a concurrent
		// unfiltered SortOrder update, settle through the keeping door
		// MarkMockAsUsed (retrying once on transient learnEnded flip) and
		// never permanently delete named reusable recordings.
		if serving.MarkMockAsUsed(*matched) {
			return true
		}
		if serving.MarkMockAsUsed(*matched) {
			return true
		}
		if matched != nil && matched.Name != "" {
			return false
		}
	}
	if matched.TestModeInfo.IsFiltered || matched.TestModeInfo.Lifetime == models.LifetimePerTest {
		if serving.DeleteFilteredMock(*matched) {
			return true
		}
		if serving.DeleteStartupMock(*matched) {
			return true
		}
	}
	if integrations.ExactServing(mockDb) {
		return serving.MarkMockAsUsed(*matched)
	}
	return false
}

func genericRefusedKey(m *models.Mock) any {
	if m != nil && m.Name != "" {
		return "name:" + m.Name
	}
	return m
}

// genericMockSpendsAsS12Pool reports whether matched is a data-plane S12
// background pool recording that answers at most once in the staging
// (mirroring exactView.spendsAsPool in pkg/agent/proxy/exact.go).
func genericMockSpendsAsS12Pool(mockDb integrations.MockMemDb, matched *models.Mock) bool {
	if matched == nil || matched.Name == "" || !integrations.S12Background(mockDb) {
		return false
	}
	if matched.IsProtocolPhase() || matched.IsAsync() || matched.ServedAsSessionCall() {
		return false
	}
	return integrations.InBackgroundPool(mockDb, matched.Name)
}

func markRefused(refused *map[any]struct{}, m *models.Mock) {
	if *refused == nil {
		*refused = make(map[any]struct{}, 4)
	}
	(*refused)[genericRefusedKey(m)] = struct{}{}
}

// isGenericRepeatableBgRead reports whether m is a reusable recording for a
// repeatable read call. When allowPerTestOutside is true (between-tests /
// outside-pool reads), LifetimePerTest recordings in the outside pool also
// repeat without failing on concurrent store-claim contention.
func isGenericRepeatableBgRead(m *models.Mock, isRead, allowPerTestOutside bool) bool {
	if !isRead || m == nil {
		return false
	}
	if models.IsMessageDelivery(m) || hasGenericMorePagesMark(m.Spec.GenericResponses) {
		return false
	}
	if !allowPerTestOutside && (m.TestModeInfo.Lifetime == models.LifetimePerTest || m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimePerTest) {
		return false
	}
	return true
}

func fuzzyMatch(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb) (bool, []models.Payload, error) {
	return fuzzyMatchWithMode(ctx, logger, reqBuff, mockDb, resolveGenericCallMode(mockDb))
}

func fuzzyMatchWithMode(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb, mode genericCallMode) (bool, []models.Payload, error) {
	ok, resp, err := fuzzyMatchWithModeCore(ctx, logger, reqBuff, mockDb, mode)
	if !ok && err == nil && !integrations.IsOutsideTest(mockDb) && integrations.DeliveredPIIMaskedFakes(mockDb) != nil {
		if fbOK, fbResp, fbErr := tryGenericMaskedOwnFallback(ctx, logger, reqBuff, mockDb); fbOK || fbErr != nil {
			return fbOK, fbResp, fbErr
		}
	}
	return ok, resp, err
}

func fuzzyMatchWithModeCore(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb, mode genericCallMode) (bool, []models.Payload, error) {
	ctx = withGenericLivePrepCache(ctx)
	ctx = withGenericShapeBucketLogger(ctx, logger)
	serving := integrations.ServingIn(ctx, mockDb)
	// Decide once at call entry before any retry loop so a mid-match view
	// close never switches an in-test call onto the released path.
	call := integrations.MarkCallRound(mockDb)
	var isReadComputed bool
	var isReadVal bool
	isReadReq := func() bool {
		if !isReadComputed {
			isReadVal = isGenericReadRequestWithDB(mockDb, reqBuff)
			isReadComputed = true
		}
		return isReadVal
	}
	outside, useOutsidePool, exact := mode.outside, mode.useOutsidePool, mode.exact
	mockReplay := integrations.MockReplaySession(mockDb) && integrations.ExactServing(mockDb)
	mockReplayOutside := mockReplay
	isAhead := func(m *models.Mock) bool {
		return outside && !useOutsidePool && m != nil && call.Read() && call.Held(m.Name)
	}
	var dynBaseOpts dynamicval.Options
	dynBaseOptsReady := false
	var openOwnGuard genericOpenOwnGuard
	var refused map[any]struct{}
	var bgClaimLost []*models.Mock
	const maxNonExactSnapRetries = 512
	const maxRepeatableBgReadClaimRetries = 64
	attempt := 0
	snapRetries := 0
	repeatableBgReadRetries := 0
	transientConsumeRetries := 0
	reqKey := sentKey(reqBuff)
	for {
		select {
		case <-ctx.Done():
			return false, nil, ctx.Err()
		default:
			if useOutsidePool {
				snap := mode.outsideSnap
				cache := mode.outsideCache
				if attempt > 0 || snap == nil {
					snap, _, cache = getGenericOutsideSnapshot(mockDb)
				}
				attempt++
				if snap == nil {
					return false, nil, nil
				}
				if attempt == 1 {
					genericStagedSnapHits.Add(1)
				}

				// 1. Ahead recordings (next-test owned): literal byte-for-byte
				// exact match only, single-use via delete door.
				if bucket := snap.aheadByKey[reqKey]; len(bucket) > 0 {
					var activeAhead []*models.Mock
					for _, am := range bucket {
						if am == nil {
							continue
						}
						if _, skip := refused[genericRefusedKey(am)]; skip {
							continue
						}
						if cache.isDeleted(am.Name) {
							continue
						}
						activeAhead = append(activeAhead, am)
					}
					if idx := findLiteralExactMatch(activeAhead, reqBuff); idx != -1 {
						if err := ctx.Err(); err != nil {
							return false, nil, err
						}
						matched := activeAhead[idx]
						responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
						copy(responseMock, matched.Spec.GenericResponses)
						updatedMock := *matched
						updatedMock.TestModeInfo.IsFiltered = false
						updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
						if !consumeGenericMock(serving, mockDb, matched, &updatedMock, true, true) {
							markRefused(&refused, matched)
							continue
						}
						cache.markDeleted(matched.Name)
						stateServed(ctx, matched, reqBuff)
						logger.Debug("Ahead mock matched identically for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
						return true, responseMock, nil
					}
				}

				// 2. Filtered exact O(1) lookup, then rare/noisy unkeyed exact,
				// then binary fuzzy fallback (skipping mocks already promoted
				// to unfiltered via UpdateUnFilteredMock).
				// When the clock moved to another day and reqBuff carries a
				// calendar date, use the date-order scorer (respecting
				// already-served status) instead of letting a wrong-distance
				// literal exact or binary fuzzy match steal the call.
				nowClock := integrations.AppClockNow(mockDb, time.Now())
				appStartCutoff := genericAppStartCutoff(mockDb)
				outsideClockDate := reqBuffContainsDateCandidate(reqBuff) &&
					(poolHasClockShiftedDate(snap.filtered, reqBuff, nowClock) || poolHasClockShiftedDate(snap.unfiltered, reqBuff, nowClock))
				outsideWrite := isGenericOutsideWriteRequest(mockDb, reqBuff)
				sentReq := newSentRequest(reqBuff)
				var matched *models.Mock
				if outsideWrite {
					// Changed writes outside a test may ONLY be answered by an
					// exact literal match OR an UNUSED recording belonging to no
					// test (neither by file nor by window), choosing the best
					// clock-distance and fewest-differing-values fit (breaking
					// ties by earliest unused in recorded order); never reuse
					// spent mocks for changed writes, never steal test-owned
					// filtered mocks on drift or via mock.Noise, and never fall
					// back to binary similarity.
					skipOwnedOut := !mockReplayOutside && !genericBeforeFirstTest(mockDb)
					var exactCandidate *models.Mock
					bareReceiptLeaveUnspent := false
					bareReceiptHandled := false
					if !mockReplayOutside {
						bareBuckets := []genericBareReceiptBucket{
							{bucket: snap.filteredByKey[reqKey], promotedMode: 1},
							{bucket: snap.unkeyedFiltered, promotedMode: 1},
							{bucket: snap.unfilteredByKey[reqKey], promotedMode: 0},
							{bucket: snap.filteredByKey[reqKey], promotedMode: 2},
							{bucket: snap.unkeyedUnfiltered, promotedMode: 0},
							{bucket: snap.unkeyedFiltered, promotedMode: 2},
						}
						if rawSpent := integrations.SpentBackground(mockDb, models.GENERIC); len(rawSpent) > 0 {
							bareBuckets = append(bareBuckets, genericBareReceiptBucket{bucket: rawSpent, alreadySpent: true})
						}
						if bm, leaveUnspent, okB := pickOutsideBareReceiptExactMulti(mockDb, bareBuckets, sentReq, refused, cache, appStartCutoff, skipOwnedOut); okB {
							exactCandidate = bm
							bareReceiptLeaveUnspent = leaveUnspent
							bareReceiptHandled = true
						}
					}
					if !bareReceiptHandled {
						exactCandidate = pickOutsideGenericLiteralExact(snap, snap.filteredByKey[reqKey], sentReq, refused, cache, 1, appStartCutoff)
						if exactCandidate == nil && len(snap.unkeyedFiltered) > 0 {
							exactCandidate = pickOutsideGenericLiteralExact(snap, snap.unkeyedFiltered, sentReq, refused, cache, 1, appStartCutoff)
						}
						if exactCandidate == nil {
							exactCandidate = pickOutsideGenericLiteralExact(snap, snap.unfilteredByKey[reqKey], sentReq, refused, cache, 0, appStartCutoff)
						}
						if exactCandidate == nil && len(snap.filteredByKey[reqKey]) > 0 {
							exactCandidate = pickOutsideGenericLiteralExact(snap, snap.filteredByKey[reqKey], sentReq, refused, cache, 2, appStartCutoff)
						}
						if exactCandidate == nil && len(snap.unkeyedUnfiltered) > 0 {
							exactCandidate = pickOutsideGenericLiteralExact(snap, snap.unkeyedUnfiltered, sentReq, refused, cache, 0, appStartCutoff)
						}
						if exactCandidate == nil && len(snap.unkeyedFiltered) > 0 {
							exactCandidate = pickOutsideGenericLiteralExact(snap, snap.unkeyedFiltered, sentReq, refused, cache, 2, appStartCutoff)
						}
						if exactCandidate != nil && skipOwnedOut && outsideMockOwnedByTest(mockDb, exactCandidate) {
							exactCandidate = nil
						}
					}
					// If outsideClockDate is true, let a same-clock-distance
					// recording win over a wrong-distance literal when one
					// exists (e.g. ack-today over ack-tomorrow), but NEVER
					// turn an exact recorded write into a refusal when no
					// same-clock-distance match exists.
					var deferredExact *models.Mock
					if exactCandidate != nil && outsideClockDate && deferLiteralExactForClockShift(exactCandidate, reqBuff, nowClock) {
						deferredExact = exactCandidate
						exactCandidate = nil
						bareReceiptLeaveUnspent = false
						bareReceiptHandled = false
					}
					matched = exactCandidate
					changedOutsideMatch := false
					outsideExhausted := bareReceiptLeaveUnspent
					outsideRefusePause := false
					var outsideBindings []genericDynamicBinding
					var outsideScopeKey genericDynamicScopeKey
					var outsideHasScope bool
					exactIsUsed := !bareReceiptHandled && matched != nil && (cache.isUsed(matched.Name) || integrations.IsRecordingUsed(mockDb, matched) || isOutsideServedOnDB(mockDb, matched))
					pause0Repeat := !appStartCutoff.IsZero() && exactIsUsed && isBeforeAppStartCutoff(matched, appStartCutoff)
					if (matched == nil || (exactIsUsed && !pause0Repeat)) && deferredExact == nil && !mockReplayOutside {
						if diskW, diskClaimed := findGenericRecordedSetExactOutside(ctx, mockDb, reqBuff, false, refused); diskW != nil {
							if err := ctx.Err(); err != nil {
								if diskClaimed {
									unclaimOutsideServedOnDB(mockDb, diskW)
								}
								return false, nil, err
							}
							responseMock := make([]models.Payload, len(diskW.Spec.GenericResponses))
							copy(responseMock, diskW.Spec.GenericResponses)
							responseMock = rewriteAMQP091ResponseChannel(diskW.Spec.GenericRequests, reqBuff, responseMock)
							if diskClaimed {
								markGenericAnswerUsedOnStore(serving, mockDb, diskW)
								if cache != nil {
									cache.markUsed(diskW.Name)
								}
							}
							stateServed(ctx, diskW, reqBuff)
							return true, responseMock, nil
						}
					}
					if !outsideClockDate && (matched == nil || (exactIsUsed && !pause0Repeat)) {
						if respDisk, okDisk := tryGenericOutsideExactDiskMock(ctx, logger, mockDb, reqBuff, sentReq, false); okDisk {
							return true, respDisk, nil
						}
					}
					// Default mode right after CloseActiveTestWindow: a late
					// async write from the test that just ended still gets its
					// own unused in-window recording before the gap pause guard
					// runs, matching the non-exact slow path.
					if matched == nil && genericIsNonExactWindowClosed(mockDb) && len(snap.pool) > 0 {
						var closedOwn []*models.Mock
						for _, m := range snap.pool {
							if m == nil || isRefusedMock(refused, m) || cache.isUsed(m.Name) {
								continue
							}
							if isNonExactClosedWindowOwnCandidate(mockDb, m) {
								closedOwn = append(closedOwn, m)
							}
						}
						if len(closedOwn) > 0 {
							if !dynBaseOptsReady {
								dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
								dynBaseOptsReady = true
							}
							dynOut := findDynamicValMatchOutcomeWithOptsClosedOwn(ctx, closedOwn, reqBuff, mockDb, dynBaseOpts, logger)
							if dynOut.index != -1 {
								matched = closedOwn[dynOut.index]
								outsideBindings = dynOut.bindings
								outsideScopeKey = dynOut.scopeKey
								outsideHasScope = dynOut.hasScope
								changedOutsideMatch = true
							}
						}
					}
					// If the only exact literal match is already used, check
					// whether an unused fitting recording of the same shape
					// remains; never override an equal repeat with a refusal
					// or another entity's answer, and at app start never cross
					// from a used Pause-0 recording into a later pause.
					if (matched == nil || exactIsUsed) && len(snap.pool) > 0 {
						if !dynBaseOptsReady {
							dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
							dynBaseOptsReady = true
						}
						writeCtx := ctx
						var sbeWriteClaim *genericShapeBucketStoreClaim
						if !exactIsUsed && !pause0Repeat {
							claimEcho, claimEp, _, _ := getGenericDynamicEcho(mockDb)
							claimEp = outsideWriteClaimEpoch(mockDb, claimEp)
							writeCtx, sbeWriteClaim = withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
								if ctx != nil && ctx.Err() != nil {
									return false
								}
								if !genericFinalMayServe(mockDb, cand, reqBuff, nil) {
									return false
								}
								if !tryClaimOutsideServedOnDB(mockDb, cand) {
									return false
								}
								if claimEcho != nil && !claimEcho.tryClaimOutsideWrite(claimEp, genericRefusedKey(cand)) {
									unclaimOutsideServedOnDB(mockDb, cand)
									return false
								}
								upd := *cand
								upd.TestModeInfo.IsFiltered = false
								upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if !consumeGenericMock(serving, mockDb, cand, &upd, true, false) {
									if claimEcho != nil {
										claimEcho.releaseOutsideWriteClaim(claimEp, genericRefusedKey(cand))
									}
									unclaimOutsideServedOnDB(mockDb, cand)
									return false
								}
								if cache != nil {
									cache.markUsed(cand.Name)
								}
								markOutsideServedOnDB(mockDb, cand)
								return true
							})
						}
						altMatched, altExhausted, altRefusePause, altExactSwitchOK, altBindings, altScope, altHasScope := matchOutsideChangedWrite(writeCtx, logger, mockDb, reqBuff, snap.pool, refused, cache, dynBaseOpts)
						if err := ctx.Err(); err != nil {
							return false, nil, err
						}
						crossesAppStart := pause0Repeat && altMatched != nil && !isBeforeAppStartCutoff(altMatched, appStartCutoff)
						poolOnce := genericMockSpendsAsS12Pool(mockDb, matched)
						allowExactDataRepeat := !poolOnce && (genericIsAtAppStart(mockDb, false) || integrations.IsSingleAnswerBytesReceiptOnly(integrations.OutsideAnswerKindGeneric, genericCanonicalAnswerBytesForPause(matched)))
						if altRefusePause {
							if !exactIsUsed || !allowExactDataRepeat {
								outsideRefusePause = true
							} else {
								outsideExhausted = true
							}
						} else if altMatched != nil && !crossesAppStart && (!exactIsUsed || (!altExhausted && altExactSwitchOK)) {
							matched = altMatched
							outsideExhausted = altExhausted
							outsideBindings = altBindings
							outsideScopeKey = altScope
							outsideHasScope = altHasScope
							changedOutsideMatch = true
						} else if exactIsUsed {
							if allowExactDataRepeat {
								outsideExhausted = true
							} else {
								outsideRefusePause = true
							}
						}
						if sbeWriteClaim != nil && sbeWriteClaim.claimed != nil && sbeWriteClaim.claimed == matched {
							outsideExhausted = true
						}
					}
					if matched == nil && deferredExact != nil {
						matched = deferredExact
						outsideRefusePause = false
						exactIsUsed = cache.isUsed(matched.Name) || integrations.IsRecordingUsed(mockDb, matched) || isOutsideServedOnDB(mockDb, matched)
						if exactIsUsed {
							poolOnce := genericMockSpendsAsS12Pool(mockDb, matched)
							allowExactDataRepeat := !poolOnce && (genericIsAtAppStart(mockDb, false) || integrations.IsSingleAnswerBytesReceiptOnly(integrations.OutsideAnswerKindGeneric, genericCanonicalAnswerBytesForPause(matched)))
							if allowExactDataRepeat {
								outsideExhausted = true
							} else {
								outsideRefusePause = true
							}
						}
					}
					if outsideRefusePause {
						return false, nil, nil
					}
					if matched != nil {
						if err := ctx.Err(); err != nil {
							return false, nil, err
						}
						if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
							markRefused(&refused, matched)
							continue
						}
						if !outsideExhausted && len(reqBuff) > 0 && len(reqBuff[0]) >= 8 && (reqBuff[0][0] == 0x01 || reqBuff[0][0] == 0x03) && genericMockInFuturePause(mockDb, matched) {
							outsideExhausted = true
						}
						var claimEcho *genericDynamicEchoState
						var claimEp uint64
						if !outsideExhausted {
							claimEcho, claimEp, _, _ = getGenericDynamicEcho(mockDb)
							claimEp = outsideWriteClaimEpoch(mockDb, claimEp)
							if !tryClaimOutsideServedOnDB(mockDb, matched) {
								markRefused(&refused, matched)
								continue
							}
							if claimEcho != nil && !claimEcho.tryClaimOutsideWrite(claimEp, genericRefusedKey(matched)) {
								unclaimOutsideServedOnDB(mockDb, matched)
								markRefused(&refused, matched)
								continue
							}
						}
						responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
						copy(responseMock, matched.Spec.GenericResponses)
						updatedMock := *matched
						updatedMock.TestModeInfo.IsFiltered = false
						updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
						if !outsideExhausted {
							if !consumeGenericMock(serving, mockDb, matched, &updatedMock, true, false) {
								if claimEcho != nil {
									claimEcho.releaseOutsideWriteClaim(claimEp, genericRefusedKey(matched))
								}
								unclaimOutsideServedOnDB(mockDb, matched)
								markRefused(&refused, matched)
								continue
							}
							cache.markUsed(matched.Name)
							if matched.TestModeInfo.IsFiltered {
								cache.markPromoted(matched.Name)
							}
							markOutsideServedOnDB(mockDb, matched)
						}
						stateServed(ctx, matched, reqBuff)
						if changedOutsideMatch {
							if claimEcho != nil && outsideHasScope && len(outsideBindings) > 0 {
								claimEcho.recordBindings(claimEp, outsideScopeKey, outsideBindings)
							}
							noteGenericOutsideWriteServe(logger, mockDb, genericOutsideWriteShape(reqBuff), updatedMock.Name)
						}
						return true, responseMock, nil
					}
					if !mockReplayOutside {
						if !dynBaseOptsReady {
							dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
						}
						ruleAFilt := orderOutsideGenericCandidates(snap.filtered, nil, cache, 1, appStartCutoff)
						ruleAUnf := orderOutsideGenericCandidates(snap.unfiltered, nil, cache, 0, appStartCutoff)
						if len(snap.filtered) > 0 {
							if promoted := orderOutsideGenericCandidates(snap.filtered, nil, cache, 2, appStartCutoff); len(promoted) > 0 {
								ruleAUnf = appendOutsideMocks(ruleAUnf, promoted)
							}
						}
						if respA, okA := outsideRuleASecondLookWithMeta(ctx, logger, mockDb, reqBuff, ruleAFilt, ruleAUnf, dynBaseOpts, false, nil, snap); okA {
							return true, respA, nil
						}
					}
					return false, nil, nil
				}
				skipOwned := !mockReplayOutside && !genericBeforeFirstTest(mockDb)
				var skipOwnedInPause func(*models.Mock) bool
				useSnapNonOwned := skipOwned && snap != nil && mockDb == unwrapGenericRootDB(mockDb)
				if skipOwned && !useSnapNonOwned {
					skipOwnedInPause = func(m *models.Mock) bool {
						return outsideMockOwnedByTest(mockDb, m)
					}
				}
				pickPauseBucket := func(bucket []*models.Mock, promMode int, unmarkedOnly bool) *models.Mock {
					if len(bucket) == 0 {
						return nil
					}
					srcBucket := bucket
					filteredNonOwned := false
					if useSnapNonOwned {
						nb, filtered := snap.filterNonOwnedBucket(mockDb, bucket)
						if len(nb) == 0 {
							return nil
						}
						srcBucket = nb
						filteredNonOwned = filtered
					}
					// try exact unmarked
					// recordings in the present pause first (when curPause > 0),
					// then exact unmarked in recorded order across all pauses;
					// only check noise-marked rows when unmarkedOnly == false.
					if !mockReplayOutside && !genericBeforeFirstTest(mockDb) {
						if curP, schedP, hasP := integrations.CurrentPauseIndex(unwrapGenericRootDB(mockDb)); hasP && schedP != nil && curP > 0 {
							var lastInCur *models.Mock
							for _, m := range srcBucket {
								if m == nil || cache.isDeleted(m.Name) {
									continue
								}
								if unmarkedOnly && genericMockHasRequestMask(m) {
									continue
								}
								if !useSnapNonOwned && skipOwnedInPause != nil && skipOwnedInPause(m) {
									continue
								}
								if _, skipRef := refused[genericRefusedKey(m)]; skipRef {
									continue
								}
								if promMode != 0 {
									prom := cache.isPromoted(m.Name)
									if (promMode == 1 && prom) || (promMode == 2 && !prom) {
										continue
									}
								}
								if rp, placed := integrations.RecordingPauseIndex(schedP, m); !placed || rp != curP {
									continue
								}
								matchedCur := false
								if genericMockHasRequestMask(m) && len(m.Noise) > 0 {
									var nc *util.NoiseChecker
									if echoSt, _, _, _ := getGenericDynamicEcho(mockDb); echoSt != nil {
										nc = echoSt.getNoiseChecker(m.Noise)
									} else {
										nc = util.NewNoiseChecker(m.Noise)
									}
									matchedCur = sentReq.isRecorded(m.Spec.GenericRequests, nc, false) || sentReq.isRecordedMasked(m.Spec.GenericRequests, nc)
									if matchedCur {
										if !dynBaseOptsReady {
											dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
											dynBaseOptsReady = true
										}
										if genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, m, reqBuff, nil, dynBaseOpts) ||
											!genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, nil, m, srcBucket, dynBaseOpts) {
											matchedCur = false
										}
									}
								} else {
									matchedCur = sentReq.isRecorded(m.Spec.GenericRequests, nil, true)
								}
								if !matchedCur {
									continue
								}
								if !cache.isUsed(m.Name) && !isOutsideServedOnDB(mockDb, m) {
									return m
								}
								lastInCur = m
							}
							if lastInCur != nil {
								return lastInCur
							}
						}
					}
					if unmarkedOnly {
						return pickOutsideGenericExact(snap, srcBucket, sentReq, refused, cache, promMode, appStartCutoff, func(m *models.Mock) bool {
							if m != nil && genericMockHasRequestMask(m) {
								return true
							}
							if !useSnapNonOwned && skipOwnedInPause != nil {
								return skipOwnedInPause(m)
							}
							return false
						})
					}
					skipMarkedElsewhere := func(m *models.Mock) bool {
						if !useSnapNonOwned && skipOwnedInPause != nil && skipOwnedInPause(m) {
							return true
						}
						if m != nil && genericMockHasRequestMask(m) {
							if !dynBaseOptsReady {
								dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
								dynBaseOptsReady = true
							}
							if genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, m, reqBuff, nil, dynBaseOpts) ||
								!genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, nil, m, srcBucket, dynBaseOpts) {
								return true
							}
						}
						return false
					}
					if useSnapNonOwned {
						return pickOutsideGenericExactWithCursorKey(snap, srcBucket, genericBucketCursorKey{first: bucket[0], nonOwned: filteredNonOwned}, sentReq, refused, cache, promMode, appStartCutoff, skipMarkedElsewhere)
					}
					return pickOutsideGenericExact(snap, bucket, sentReq, refused, cache, promMode, appStartCutoff, skipMarkedElsewhere)
				}
				// check exact unmarked byte-equal
				// recordings across ALL pauses (RAM present-pause-first -> RAM
				// recorded order -> O(1) RecordedSet disk lookup for evicted
				// pauses) BEFORE clock-shift dynamic matching or noise-marked
				// rows.
				if matched == nil && isReadReq() && !mockReplayOutside {
					matched = pickPauseBucket(snap.filteredByKey[reqKey], 1, true)
					if matched == nil && len(snap.unfilteredByKey[reqKey]) > 0 {
						matched = pickPauseBucket(snap.unfilteredByKey[reqKey], 0, true)
					}
					if matched == nil && len(snap.filteredByKey[reqKey]) > 0 {
						matched = pickPauseBucket(snap.filteredByKey[reqKey], 2, true)
					}
					if matched == nil && len(snap.unkeyedFiltered) > 0 {
						matched = pickPauseBucket(snap.unkeyedFiltered, 1, true)
					}
					if matched == nil && len(snap.unkeyedUnfiltered) > 0 {
						matched = pickPauseBucket(snap.unkeyedUnfiltered, 0, true)
					}
					if matched == nil && len(snap.unkeyedFiltered) > 0 {
						matched = pickPauseBucket(snap.unkeyedFiltered, 2, true)
					}
					if matched == nil {
						if diskR, diskClaimed := findGenericRecordedSetExactOutside(ctx, mockDb, reqBuff, true, refused); diskR != nil {
							if err := ctx.Err(); err != nil {
								return false, nil, err
							}
							responseMock := make([]models.Payload, len(diskR.Spec.GenericResponses))
							copy(responseMock, diskR.Spec.GenericResponses)
							responseMock = rewriteAMQP091ResponseChannel(diskR.Spec.GenericRequests, reqBuff, responseMock)
							if diskClaimed {
								markGenericAnswerUsedOnStore(serving, mockDb, diskR)
								markOutsideServedOnDB(mockDb, diskR)
								if cache != nil {
									cache.markUsed(diskR.Name)
								}
							}
							stateServed(ctx, diskR, reqBuff)
							return true, responseMock, nil
						}
					}
				}
				if matched == nil && outsideClockDate && len(snap.filtered) > 0 {
					ordered := orderOutsideGenericCandidates(snap.filtered, refused, cache, 1, appStartCutoff)
					if !mockReplayOutside {
						ordered = filterOutsideNoTestOwnedWithSnap(mockDb, snap, ordered)
					}
					if len(ordered) > 0 {
						if !dynBaseOptsReady {
							dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
							dynBaseOptsReady = true
						}
						if gapHandled, gapChosen := tryGenericShapeBucketGapRead(ctx, mockDb, reqBuff, snap.filtered, nil, refused, cache, appStartCutoff, !mockReplayOutside, dynBaseOpts, "gap_filt"); gapHandled {
							matched = gapChosen
						} else {
							outDyn := findDynamicValMatchOutcomeWithOptsServed(ctx, ordered, reqBuff, mockDb, dynBaseOpts, logger, true, func(m *models.Mock) bool {
								return m != nil && (cache.isUsed(m.Name) || integrations.IsOutsidePoolUsed(mockDb, m.Name) || integrations.PoolOwnedClaimed(mockDb, m.Name) || isOutsideServedOnDB(mockDb, m))
							})
							if err := ctx.Err(); err != nil {
								return false, nil, err
							}
							if outDyn.unclearReason == "work_limit_exceeded" {
								return false, nil, nil
							}
							if outDyn.index != -1 {
								matched = ordered[outDyn.index]
							}
						}
					}
				}
				isTDSHandshake := len(reqBuff) > 0 && isTDSHandshakeRawStrict(reqBuff[0])
				if matched == nil {
					matched = pickPauseBucket(snap.filteredByKey[reqKey], 1, false)
					if matched == nil && !isTDSHandshake && len(snap.unkeyedFiltered) > 0 {
						matched = pickPauseBucket(snap.unkeyedFiltered, 1, false)
					}
					if matched == nil && !isTDSHandshake && len(snap.maskedFiltered) > 0 && ((len(snap.maskedFiltered) <= 64 && !isTDSReadPacketBuf(reqBuff)) || !isReadReq()) {
						matched = pickPauseBucket(snap.maskedFiltered, 1, false)
					}
				}
				if matched != nil {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
						markRefused(&refused, matched)
						continue
					}
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					repeatableOutsideRead := isGenericRepeatableBgRead(matched, isReadReq() || isTDSHandshake, true)
					laterPauseTDSRead := isReadReq() && isTDSReadPacketBuf(reqBuff) && genericMockInFuturePause(mockDb, matched)
					if isTDSHandshake && repeatableOutsideRead {
						rememberGenericTDSHandshake(mockDb, matched)
						if !tryClaimGenericTDSHandshakeConsume(mockDb, matched) {
							stateServed(ctx, matched, reqBuff)
							return true, responseMock, nil
						}
					}
					if laterPauseTDSRead || (repeatableOutsideRead && isOutsideServedOnDB(mockDb, matched)) {
						stateServed(ctx, matched, reqBuff)
						if outside && !isExactOrMaskedMatch(matched, reqBuff) {
							noteGenericOutsideServe(logger, mockDb, updatedMock.Name)
						}
						return true, responseMock, nil
					}
					if !consumeGenericMock(serving, mockDb, matched, &updatedMock, true, false) {
						if repeatableOutsideRead {
							if isTDSHandshake {
								markGenericAnswerUsedOnStore(serving, mockDb, matched)
							}
							stateServed(ctx, matched, reqBuff)
							if outside && !isExactOrMaskedMatch(matched, reqBuff) {
								noteGenericOutsideServe(logger, mockDb, updatedMock.Name)
							}
							return true, responseMock, nil
						}
						if transientConsumeRetries < 2 {
							transientConsumeRetries++
						} else {
							markRefused(&refused, matched)
						}
						continue
					}
					cache.markUsed(matched.Name)
					cache.markPromoted(matched.Name)
					markOutsideServedOnDB(mockDb, matched)
					stateServed(ctx, matched, reqBuff)
					if outside && !isExactOrMaskedMatch(matched, reqBuff) {
						noteGenericOutsideServe(logger, mockDb, updatedMock.Name)
					}
					logger.Debug("Filtered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}

				// 3. Unfiltered exact O(1) lookup (including filtered mocks
				// promoted to IsFiltered=false), then rare/noisy unkeyed exact,
				// then exact on-disk lookup BEFORE any RAM similarity fallback.
				if outsideClockDate && (len(snap.unfiltered) > 0 || len(snap.filtered) > 0) && (mockReplayOutside || !snap.allMocksOwnedByTest(mockDb)) {
					if !dynBaseOptsReady {
						dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
						dynBaseOptsReady = true
					}
					if gapHandled, gapChosen := tryGenericShapeBucketGapRead(ctx, mockDb, reqBuff, snap.unfiltered, snap.filtered, refused, cache, appStartCutoff, !mockReplayOutside, dynBaseOpts, "gap_unf"); gapHandled {
						if gapChosen == nil {
							return false, nil, nil
						}
						matched = gapChosen
					} else {
						isOutsideUsed := func(m *models.Mock) bool {
							return m != nil && (cache.isUsed(m.Name) || integrations.IsRecordingUsed(mockDb, m) || integrations.IsOutsidePoolUsed(mockDb, m.Name) || integrations.PoolOwnedClaimed(mockDb, m.Name) || isOutsideServedOnDB(mockDb, m))
						}
						var dynCands []*models.Mock
						if narrowed, okNarrow := narrowGenericOutsideSnapByBodyKey(ctx, logger, mockDb, "out_dyn", snap, reqBuff, refused, cache, appStartCutoff, !mockReplayOutside, !isReadReq(), isOutsideUsed); okNarrow {
							dynCands = narrowed
						} else {
							ordered := orderOutsideGenericCandidates(snap.unfiltered, refused, cache, 0, appStartCutoff)
							if len(snap.filtered) > 0 {
								promoted := orderOutsideGenericCandidates(snap.filtered, refused, cache, 2, appStartCutoff)
								if len(promoted) > 0 {
									ordered = appendOutsideMocks(ordered, promoted)
								}
							}
							if !mockReplayOutside {
								ordered = filterOutsideNoTestOwnedWithSnap(mockDb, snap, ordered)
							}
							dynCands = ordered
						}
						if len(dynCands) > 0 {
							outDyn := findDynamicValMatchOutcomeWithOptsServed(ctx, dynCands, reqBuff, mockDb, dynBaseOpts, logger, true, isOutsideUsed)
							if err := ctx.Err(); err != nil {
								return false, nil, err
							}
							if outDyn.unclearReason == "work_limit_exceeded" {
								return false, nil, nil
							}
							if outDyn.index != -1 {
								matched = dynCands[outDyn.index]
							}
						}
					}
				}
				deferMaskedToGapRead := isReadReq() && (mockReplayOutside || !snap.allMocksOwnedByTest(mockDb)) &&
					!genericShapeBucketRAMTooSmall(mockDb, len(snap.unfiltered)+len(snap.filtered)) &&
					(len(snap.maskedUnfiltered) > 64 || len(snap.maskedFiltered) > 64 || (isTDSReadPacketBuf(reqBuff) && (len(snap.maskedUnfiltered) > 0 || len(snap.maskedFiltered) > 0)))
				if matched == nil {
					matched = pickPauseBucket(snap.unfilteredByKey[reqKey], 0, false)
					if matched == nil && len(snap.filteredByKey[reqKey]) > 0 {
						matched = pickPauseBucket(snap.filteredByKey[reqKey], 2, false)
					}
					if matched == nil && isTDSHandshake && !mockReplayOutside {
						if total := totalBytes(reqBuff); total >= 8 && total <= 64*1024 {
							hsRaw := joinChunksBounded(reqBuff, total)
							skipHS := func(m *models.Mock) bool {
								if isRefusedMock(refused, m) || cache.isDeleted(m.Name) {
									return true
								}
								if !appStartCutoff.IsZero() && !isBeforeAppStartCutoff(m, appStartCutoff) {
									return true
								}
								return !mockReplayOutside && !genericBeforeFirstTest(mockDb) && snap.isOwnedByTest(mockDb, m)
							}
							skipHSRelaxed := func(m *models.Mock) bool {
								if isRefusedMock(refused, m) {
									return true
								}
								if !appStartCutoff.IsZero() && !isBeforeAppStartCutoff(m, appStartCutoff) {
									return true
								}
								return !mockReplayOutside && !genericBeforeFirstTest(mockDb) && snap.isOwnedByTest(mockDb, m)
							}
							var hm *models.Mock
							switch hsRaw[0] {
							case 0x10:
								hm = matchTDSLogin7MockInList(snap.tdsLogin7, hsRaw, skipHS)
								if hm == nil {
									hm = matchTDSLogin7MockInList(snap.tdsLogin7, hsRaw, skipHSRelaxed)
								}
								if hm == nil {
									if spentBg := integrations.SpentBackground(mockDb, models.GENERIC); len(spentBg) > 0 {
										hm = matchTDSLogin7MockInList(spentBg, hsRaw, skipHSRelaxed)
									}
								}
								if hm == nil {
									hm = lookupGenericTDSHandshakeCache(ctx, mockDb, 0x10, hsRaw, skipHSRelaxed)
								}
							case 0x12:
								hm = matchTDSPreloginMockInList(snap.tdsPrelogin, hsRaw, skipHS)
								if hm == nil {
									hm = matchTDSPreloginMockInList(snap.tdsPrelogin, hsRaw, skipHSRelaxed)
								}
								if hm == nil {
									if spentBg := integrations.SpentBackground(mockDb, models.GENERIC); len(spentBg) > 0 {
										hm = matchTDSPreloginMockInList(spentBg, hsRaw, skipHSRelaxed)
									}
								}
								if hm == nil {
									hm = lookupGenericTDSHandshakeCache(ctx, mockDb, 0x12, hsRaw, skipHSRelaxed)
								}
							}
							if hm != nil {
								rememberGenericTDSHandshake(mockDb, hm)
								matched = hm
							} else if !mockReplayOutside {
								if !dynBaseOptsReady {
									dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
									dynBaseOptsReady = true
								}
								if okCold, coldResp := tryMatchColdCacheRead(ctx, logger, reqBuff, mockDb, dynBaseOpts); okCold {
									return true, coldResp, nil
								}
								if isTDSHandshakeRawStrict(hsRaw) && !hasPayloadHook() {
									return false, nil, nil
								}
							}
						}
					}
					if matched == nil && !isTDSHandshake && len(snap.unkeyedUnfiltered) > 0 {
						matched = pickPauseBucket(snap.unkeyedUnfiltered, 0, false)
					}
					if matched == nil && !isTDSHandshake && len(snap.unkeyedFiltered) > 0 {
						matched = pickPauseBucket(snap.unkeyedFiltered, 2, false)
					}
					pickMaskedOutside := func() *models.Mock {
						if len(snap.maskedUnfiltered)+len(snap.maskedFiltered) > genericBodyKeyMinPoolSize {
							if narrowedM, okM := narrowGenericOutsideSnapByBodyKey(ctx, logger, mockDb, "gap_read:bk", snap, reqBuff, refused, cache, appStartCutoff, !mockReplayOutside, !isReadReq(), nil); okM {
								var nUnf, nFilt []*models.Mock
								for _, m := range narrowedM {
									if m == nil || !genericMockHasRequestMask(m) {
										continue
									}
									if m.TestModeInfo.IsFiltered && !cache.isPromoted(m.Name) {
										nFilt = append(nFilt, m)
									} else {
										nUnf = append(nUnf, m)
									}
								}
								if len(nUnf) > 0 {
									if pick := pickPauseBucket(nUnf, 0, false); pick != nil {
										return pick
									}
								}
								if len(nFilt) > 0 {
									if pick := pickPauseBucket(nFilt, 2, false); pick != nil {
										return pick
									}
								}
								return nil
							}
						}
						if len(snap.maskedUnfiltered) > 0 {
							if pick := pickPauseBucket(snap.maskedUnfiltered, 0, false); pick != nil {
								return pick
							}
						}
						if len(snap.maskedFiltered) > 0 {
							return pickPauseBucket(snap.maskedFiltered, 2, false)
						}
						return nil
					}
					if !deferMaskedToGapRead && !isTDSHandshake {
						if matched == nil && (len(snap.maskedUnfiltered) > 0 || len(snap.maskedFiltered) > 0) {
							matched = pickMaskedOutside()
						}
					}
				}
				if matched == nil && !isTDSHandshake && !outsideClockDate && isReadReq() && (mockReplayOutside || !snap.allMocksOwnedByTest(mockDb)) && !genericShapeBucketRAMTooSmall(mockDb, len(snap.unfiltered)+len(snap.filtered)) {
					if !dynBaseOptsReady {
						dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
						dynBaseOptsReady = true
					}
					if gapHandled, gapChosen := tryGenericShapeBucketGapRead(ctx, mockDb, reqBuff, snap.unfiltered, snap.filtered, refused, cache, appStartCutoff, !mockReplayOutside, dynBaseOpts, "gap_read"); gapHandled {
						if gapChosen == nil {
							return false, nil, nil
						}
						if err := ctx.Err(); err != nil {
							return false, nil, err
						}
						if !genericFinalMayServe(mockDb, gapChosen, reqBuff, nil) {
							markRefused(&refused, gapChosen)
							continue
						}
						responseMock := make([]models.Payload, len(gapChosen.Spec.GenericResponses))
						copy(responseMock, gapChosen.Spec.GenericResponses)
						if !isTDSReadPacketBuf(reqBuff) || (!genericMockInFuturePause(mockDb, gapChosen) && !outsideMockOwnedByTest(mockDb, gapChosen)) {
							markGenericAnswerUsedOnStore(serving, mockDb, gapChosen)
						}
						stateServed(ctx, gapChosen, reqBuff)
						if outside && !isExactOrMaskedMatch(gapChosen, reqBuff) {
							noteGenericOutsideServe(logger, mockDb, gapChosen.Name)
						}
						return true, responseMock, nil
					}
					if deferMaskedToGapRead && (len(snap.maskedUnfiltered) > 0 || len(snap.maskedFiltered) > 0) {
						if len(snap.maskedUnfiltered)+len(snap.maskedFiltered) > genericBodyKeyMinPoolSize {
							if narrowedM, okM := narrowGenericOutsideSnapByBodyKey(ctx, logger, mockDb, "rulea_unf", snap, reqBuff, refused, cache, appStartCutoff, !mockReplayOutside, !isReadReq(), nil); okM {
								var nUnf, nFilt []*models.Mock
								for _, m := range narrowedM {
									if m == nil || !genericMockHasRequestMask(m) {
										continue
									}
									if m.TestModeInfo.IsFiltered && !cache.isPromoted(m.Name) {
										nFilt = append(nFilt, m)
									} else {
										nUnf = append(nUnf, m)
									}
								}
								if len(nUnf) > 0 {
									matched = pickPauseBucket(nUnf, 0, false)
								}
								if matched == nil && len(nFilt) > 0 {
									matched = pickPauseBucket(nFilt, 2, false)
								}
							} else {
								if len(snap.maskedUnfiltered) > 0 {
									matched = pickPauseBucket(snap.maskedUnfiltered, 0, false)
								}
								if matched == nil && len(snap.maskedFiltered) > 0 {
									matched = pickPauseBucket(snap.maskedFiltered, 2, false)
								}
							}
						} else {
							if len(snap.maskedUnfiltered) > 0 {
								matched = pickPauseBucket(snap.maskedUnfiltered, 0, false)
							}
							if matched == nil && len(snap.maskedFiltered) > 0 {
								matched = pickPauseBucket(snap.maskedFiltered, 2, false)
							}
						}
					}
				}
				matchedUsed := matched != nil && (cache.isUsed(matched.Name) || integrations.IsRecordingUsed(mockDb, matched))
				pause0ReadRepeat := !appStartCutoff.IsZero() && matchedUsed && isBeforeAppStartCutoff(matched, appStartCutoff)
				if !outsideClockDate && !isTDSHandshake && (matched == nil || (matchedUsed && !pause0ReadRepeat)) {
					if respDisk, okDisk := tryGenericOutsideExactDiskMock(ctx, logger, mockDb, reqBuff, sentReq, isReadReq()); okDisk {
						return true, respDisk, nil
					}
				}
				if matched == nil && !genericExactMatching(mockDb) {
					var m0OutRaw []byte
					var m0OutAllow func(*models.Mock) bool
					if total := totalBytes(reqBuff); total > 0 && total <= maxGenericDynamicValBytes {
						m0OutRaw = joinChunksBounded(reqBuff, total)
						m0OutAllow = func(cand *models.Mock) bool {
							return !m0OpenTestBinaryFallbackBlocked(mockDb, cand, m0OutRaw, reqBuff)
						}
					}
					if len(snap.filtered) > 0 {
						ordered := orderOutsideGenericCandidates(snap.filtered, refused, cache, 1, appStartCutoff)
						if m0OutAllow != nil {
							if idx := findBinaryMatchFiltered(ordered, reqBuff, m0OutRaw, 0.9, m0OutAllow); idx != -1 {
								matched = ordered[idx]
							}
						} else if idx := findBinaryMatch(ordered, reqBuff, 0.9); idx != -1 {
							matched = ordered[idx]
						}
					}
					if matched == nil && (len(snap.unfiltered) > 0 || len(snap.filtered) > 0) {
						ordered := orderOutsideGenericCandidates(snap.unfiltered, refused, cache, 0, appStartCutoff)
						if len(snap.filtered) > 0 {
							promoted := orderOutsideGenericCandidates(snap.filtered, refused, cache, 2, appStartCutoff)
							if len(promoted) > 0 {
								ordered = appendOutsideMocks(ordered, promoted)
							}
						}
						if len(ordered) > 0 {
							if m0OutAllow != nil {
								if idx := findBinaryMatchFiltered(ordered, reqBuff, m0OutRaw, 0.4, m0OutAllow); idx != -1 {
									matched = ordered[idx]
								}
							} else if idx := findBinaryMatch(ordered, reqBuff, 0.4); idx != -1 {
								matched = ordered[idx]
							}
						}
					}
				}
				if matched != nil {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
						markRefused(&refused, matched)
						continue
					}
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					repeatableOutsideRead := isGenericRepeatableBgRead(matched, isReadReq() || isTDSHandshake, true)
					laterPauseTDSRead := isReadReq() && isTDSReadPacketBuf(reqBuff) && genericMockInFuturePause(mockDb, matched)
					if isTDSHandshake && repeatableOutsideRead {
						rememberGenericTDSHandshake(mockDb, matched)
						if !tryClaimGenericTDSHandshakeConsume(mockDb, matched) {
							stateServed(ctx, matched, reqBuff)
							return true, responseMock, nil
						}
					}
					if laterPauseTDSRead || (repeatableOutsideRead && isOutsideServedOnDB(mockDb, matched)) {
						stateServed(ctx, matched, reqBuff)
						if outside && !isExactOrMaskedMatch(matched, reqBuff) {
							noteGenericOutsideServe(logger, mockDb, updatedMock.Name)
						}
						return true, responseMock, nil
					}
					if !consumeGenericMock(serving, mockDb, matched, &updatedMock, true, false) {
						if repeatableOutsideRead {
							if isTDSHandshake {
								markGenericAnswerUsedOnStore(serving, mockDb, matched)
							}
							stateServed(ctx, matched, reqBuff)
							if outside && !isExactOrMaskedMatch(matched, reqBuff) {
								noteGenericOutsideServe(logger, mockDb, updatedMock.Name)
							}
							return true, responseMock, nil
						}
						if transientConsumeRetries < 2 {
							transientConsumeRetries++
						} else {
							markRefused(&refused, matched)
						}
						continue
					}
					cache.markUsed(matched.Name)
					markOutsideServedOnDB(mockDb, matched)
					stateServed(ctx, matched, reqBuff)
					if outside && !isExactOrMaskedMatch(matched, reqBuff) {
						noteGenericOutsideServe(logger, mockDb, updatedMock.Name)
					}
					logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}
				if genericExactMatching(mockDb) && !mockReplayOutside && !isTDSHandshake {
					if !dynBaseOptsReady {
						dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
					}
					isOutsideUsedA := func(m *models.Mock) bool {
						return m != nil && (cache.isUsed(m.Name) || integrations.IsRecordingUsed(mockDb, m) || integrations.IsOutsidePoolUsed(mockDb, m.Name) || integrations.PoolOwnedClaimed(mockDb, m.Name) || isOutsideServedOnDB(mockDb, m))
					}
					if narrowedA, okNarrowA := func() ([]*models.Mock, bool) {
						atStart := genericBeforeFirstTest(mockDb)
						if (atStart && (!isTDSReadPacketBuf(reqBuff) || len(snap.unfiltered)+len(snap.filtered) <= 256)) || snap.allMocksOwnedByTest(mockDb) {
							return nil, false
						}
						narrowed, okN := narrowGenericOutsideSnapByBodyKey(ctx, logger, mockDb, "rulea_unf", snap, reqBuff, nil, cache, appStartCutoff, false, !isReadReq(), isOutsideUsedA)
						if atStart {
							if !okN || len(narrowed) == 0 {
								return nil, false
							}
							if len(narrowed) >= 2 {
								firstResp := narrowed[0].Spec.GenericResponses
								for _, nm := range narrowed[1:] {
									if !sameGenericResponses(firstResp, nm.Spec.GenericResponses) {
										return nil, false
									}
								}
							}
						}
						return narrowed, okN
					}(); okNarrowA {
						var ruleAFilt []*models.Mock
						var ruleAUnf []*models.Mock
						for _, m := range narrowedA {
							if m == nil {
								continue
							}
							if m.TestModeInfo.IsFiltered && !cache.isPromoted(m.Name) {
								ruleAFilt = append(ruleAFilt, m)
							} else {
								ruleAUnf = append(ruleAUnf, m)
							}
						}
						if respA, okA := outsideRuleASecondLookWithMeta(ctx, logger, mockDb, reqBuff, ruleAFilt, ruleAUnf, dynBaseOpts, isReadReq(), nil, nil); okA {
							return true, respA, nil
						}
					} else {
						ruleAFilt := orderOutsideGenericCandidates(snap.filtered, nil, cache, 1, appStartCutoff)
						ruleAUnf := orderOutsideGenericCandidates(snap.unfiltered, nil, cache, 0, appStartCutoff)
						if len(snap.filtered) > 0 {
							if promoted := orderOutsideGenericCandidates(snap.filtered, nil, cache, 2, appStartCutoff); len(promoted) > 0 {
								ruleAUnf = appendOutsideMocks(ruleAUnf, promoted)
							}
						}
						ruleASnap := snap
						if totalA := totalBytes(reqBuff); totalA >= 8 && totalA <= 64*1024 {
							if rawA := joinChunksBounded(reqBuff, totalA); isTDSHandshakeRaw(rawA) {
								pktType := rawA[0]
								filterSameTDSType := func(in []*models.Mock) []*models.Mock {
									var out []*models.Mock
									for _, m := range in {
										if recRaw, okRec := mockRecordedRawBounded(m); okRec && len(recRaw) >= 8 && recRaw[0] == pktType {
											out = append(out, m)
										}
									}
									return out
								}
								ruleAFilt = filterSameTDSType(ruleAFilt)
								ruleAUnf = filterSameTDSType(ruleAUnf)
								ruleASnap = nil
							}
						}
						if respA, okA := outsideRuleASecondLookWithMeta(ctx, logger, mockDb, reqBuff, ruleAFilt, ruleAUnf, dynBaseOpts, isReadReq(), nil, ruleASnap); okA {
							return true, respA, nil
						}
					}
				}
				return false, nil, nil
			}

			// Fast (scopeKey, StagingGeneration)-keyed path for exact in-test
			// calls: avoids calling GetSessionMocks() and scanning all N
			// recordings on every call in 2k-10k test sets. Bypassed on retry
			// (attempt > 0) after any refused consume so a refused consume
			// always re-reads the store fresh.
			if exact && attempt == 0 && !outside && !integrations.OutsideTestView(mockDb) && genericStoreViewKept(mockDb) {
				if gen, hasGen := integrations.StagingGenerationOf(mockDb, models.GENERIC); hasGen && gen != 0 && integrations.KeptGeneration(gen) {
					if echo, _, snapScopeKey, _ := getGenericDynamicEcho(mockDb); echo != nil {
						snap, snapErr := echo.getOrBuildStagedSnapshot(ctx, mockDb, snapScopeKey, gen)
						if snapErr != nil {
							return false, nil, fmt.Errorf("error while getting session mocks: %w", snapErr)
						}
						if snap != nil {
							genericStagedSnapHits.Add(1)
							attempt++
							sentReqVal := sentRequest{pieces: reqBuff, total: totalBytes(reqBuff)}
							sentReq := &sentReqVal
							nowClock := integrations.AppClockNow(mockDb, time.Now())
							// Door (a) literal exact O(1): filtered -> ownUnf.
							// When the clock moved to another day and reqBuff
							// carries a calendar date, defer literal exact to
							// Door (d) so any recording at the same clock
							// distance beats a wrong-distance equal.
							// On a lost concurrent consume, mark that slot gone
							// and stay inside the O(1) snapshot retry loop so
							// 200 concurrent callers never invalidate the shared
							// snapshot or fall back to GetSessionMocks().
							for {
								candFilt := snap.pickLiteral(snap.filteredSingle, snap.filteredMulti, reqKey, sentReq, refused)
								if candFilt != nil && !mockReplay && deferLiteralExactForClockShift(candFilt, reqBuff, nowClock) {
									candFilt = nil
								}
								candOwnUnf := snap.pickLiteral(snap.ownUnfSingle, snap.ownUnfMulti, reqKey, sentReq, refused)
								for candOwnUnf != nil && isGenericOpenTestOwnedSessionCandidate(mockDb, candOwnUnf) && isGenericMockAlreadyConsumedInTest(mockDb, candOwnUnf) {
									snap.markGone(candOwnUnf)
									candOwnUnf = snap.pickLiteral(snap.ownUnfSingle, snap.ownUnfMulti, reqKey, sentReq, refused)
								}
								if candOwnUnf != nil && !mockReplay && deferLiteralExactForClockShift(candOwnUnf, reqBuff, nowClock) {
									candOwnUnf = nil
								}
								var matched *models.Mock
								fromFiltered := true
								switch {
								case candFilt != nil && candOwnUnf != nil:
									if isGenericOpenTestOwnedSessionCandidate(mockDb, candOwnUnf) &&
										!integrations.IsRecordingUsed(mockDb, candOwnUnf) &&
										genericMockPlaceEarlier(candOwnUnf, candFilt) {
										matched = candOwnUnf
										fromFiltered = false
									} else {
										matched = candFilt
									}
								case candFilt != nil:
									matched = candFilt
								case candOwnUnf != nil:
									matched = candOwnUnf
									fromFiltered = false
								}
								if matched == nil {
									break
								}
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
								copy(responseMock, matched.Spec.GenericResponses)
								updatedMock := *matched
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								consumed := consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey)
								if !consumed {
									snap.markGone(matched)
									markRefused(&refused, matched)
									continue
								}
								snap.markGone(matched)
								stateServed(ctx, matched, reqBuff)
								if fromFiltered {
									logger.Debug("Filtered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
								} else {
									logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
								}
								return true, responseMock, nil
							}

							// O(1) masked exact checks preserving recorded order
							// and chunk-coalescing independence. Never used under
							// MockReplaySession (matches the released version nc=nil exact).
							pickStagedMasked := func(viewTag string, pool []*models.Mock, byPiece map[uint64][]genericMaskedPieceEntry, fall []genericMaskedPieceEntry, all []genericMaskedPieceEntry, pieceMask uint64, hasNoise bool, bucketTotal int) *models.Mock {
								if !hasNoise || len(all) < bucketTotal || reqBuffLooksLikeJSON(reqBuff) {
									return nil
								}
								if len(pool) > genericBodyKeyMinPoolSize && isReadReq() && (len(reqBuff) == 0 || !isTDSHandshakeRawStrict(reqBuff[0])) && getOrDetectGenericPoolStrictPIIMask(mockDb, pool) != 0 {
									for _, piece := range reqBuff {
										if reqBytesContainDateCandidate(piece) {
											return nil
										}
									}
									if !dynBaseOptsReady {
										dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
										dynBaseOptsReady = true
									}
									if narrowed, okN := narrowGenericCandidatesByBodyKeyWithOpts(ctx, logger, mockDb, viewTag, pool, reqBuff, false, nil, dynBaseOpts); okN {
										for _, m := range narrowed {
											if m == nil || snap.isGone(m) || isRefusedMock(refused, m) || len(m.Noise) == 0 {
												continue
											}
											if sentReq.isRecordedMasked(m.Spec.GenericRequests, echo.getNoiseChecker(m.Noise)) {
												return m
											}
										}
										return nil
									}
								}
								return snap.pickMasked(byPiece, fall, all, pieceMask, hasNoise, bucketTotal, reqBuff, sentReq, refused)
							}
							var maskedFiltered, maskedOwnUnf *models.Mock
							if !mockReplay {
								filtViewTag := "snap_filt_masked"
								if len(snap.ownUnf) == 0 {
									filtViewTag = "snap_own_dyn"
								}
								maskedFiltered = pickStagedMasked(filtViewTag, snap.filtered, snap.maskedFilteredByPiece, snap.maskedFilteredFall, snap.maskedFilteredAll, snap.maskedFiltPieceMask, snap.hasNoiseFiltered, len(snap.filtered))
								maskedOwnUnf = pickStagedMasked("snap_own_unf_masked", snap.ownUnf, snap.maskedOwnUnfByPiece, snap.maskedOwnUnfFall, snap.maskedOwnUnfAll, snap.maskedOwnPieceMask, snap.hasNoiseOwnUnf, len(snap.ownUnf))
							}

							// Door (b): answered own equal live repeat (or equal recorded
							// read whose own recording was consumed by another call).
							if maskedFiltered == nil && maskedOwnUnf == nil {
								lastOwn, ok := findAnsweredOwnEqual(mockDb, reqBuff, reqKey)
								if !ok {
									if recOwn, okRec := lookupAnsweredOwnRecorded(mockDb, reqBuff, reqKey); okRec &&
										isGenericReadForRepeat(mockDb, recOwn, reqBuff, isReadReq) &&
										!deferLiteralExactForClockShift(recOwn, reqBuff, nowClock) {
										lastOwn, ok = recOwn, true
									}
								}
								if ok {
									if err := ctx.Err(); err != nil {
										return false, nil, err
									}
									var nextOwn *models.Mock
									ff, fo, fa, _ := snap.cursors()
									if lastKey, okLast := recordedKey(lastOwn); okLast {
										nextOwn = snap.pickLiteralByRecorded(snap.filteredSingle, snap.filteredMulti, lastKey, lastOwn, refused)
										if nextOwn == nil {
											for {
												cand := snap.pickLiteralByRecorded(snap.ownUnfSingle, snap.ownUnfMulti, lastKey, lastOwn, refused)
												if cand == nil {
													break
												}
												if isGenericMockAlreadyConsumedInTest(mockDb, cand) {
													snap.markGone(cand)
													continue
												}
												nextOwn = cand
												break
											}
										}
									} else {
										for _, cand := range snap.filtered[ff:] {
											if cand == nil || snap.isGone(cand) || isRefusedMock(refused, cand) {
												continue
											}
											if sameRequests(cand.Spec.GenericRequests, lastOwn.Spec.GenericRequests) {
												nextOwn = cand
												break
											}
										}
										if nextOwn == nil {
											for _, cand := range snap.ownUnf[fo:] {
												if cand == nil || snap.isGone(cand) || isRefusedMock(refused, cand) || isGenericMockAlreadyConsumedInTest(mockDb, cand) {
													continue
												}
												if sameRequests(cand.Spec.GenericRequests, lastOwn.Spec.GenericRequests) {
													nextOwn = cand
													break
												}
											}
										}
									}
									if nextOwn == nil && isReadReq() && fa < len(snap.ownAll) {
										if !dynBaseOptsReady {
											dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
											dynBaseOptsReady = true
										}
										if !dynBaseOpts.MockReplay && !integrations.MockReplaySession(mockDb) {
											nextOwn = snap.findNextUnusedSameRecordedCall(lastOwn, fa, refused)
										}
									}
									if nextOwn != nil {
										if !genericFinalMayServe(mockDb, nextOwn, reqBuff, nil) {
											markRefused(&refused, nextOwn)
											if snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											}
											continue
										}
										responseMock := make([]models.Payload, len(nextOwn.Spec.GenericResponses))
										copy(responseMock, nextOwn.Spec.GenericResponses)
										responseMock = rewriteAMQP091ResponseChannel(nextOwn.Spec.GenericRequests, reqBuff, responseMock)
										updatedMock := *nextOwn
										updatedMock.TestModeInfo.IsFiltered = false
										updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
										if !consumeOwnAndRecordLive(serving, mockDb, nextOwn, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
											snap.markGone(nextOwn)
											markRefused(&refused, nextOwn)
											if snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											} else if !snap.nonExact {
												echo.invalidateStagedSnapshot(snapScopeKey, gen)
											}
											continue
										}
										snap.markGone(nextOwn)
										stateServed(ctx, nextOwn, reqBuff)
										logger.Debug("Repeated live call advanced to next unused own recording", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
										return true, responseMock, nil
									}
									if isGenericReadForRepeat(mockDb, lastOwn, reqBuff, isReadReq) {
										opts := dynBaseOpts
										if !dynBaseOptsReady {
											opts = integrations.DynamicValOptions(mockDb, time.Time{})
										}
										if newerAns, okNewer := findNormalizedAnsweredOwnReadAfter(mockDb, reqBuff, opts, lastOwn); okNewer {
											lastOwn = newerAns
										}
										responseMock := make([]models.Payload, len(lastOwn.Spec.GenericResponses))
										copy(responseMock, lastOwn.Spec.GenericResponses)
										responseMock = rewriteAMQP091ResponseChannel(lastOwn.Spec.GenericRequests, reqBuff, responseMock)
										stateServed(ctx, lastOwn, reqBuff)
										logger.Debug("Repeated equal read answered from own last recording", zap.String("Mock", lastOwn.Name))
										return true, responseMock, nil
									}
									if mockReplay {
										return false, nil, nil
									}
									if !dynBaseOptsReady {
										dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
										dynBaseOptsReady = true
									}
									skipFn := func(m *models.Mock) bool {
										return snap.isGone(m) || isRefusedMock(refused, m)
									}
									dynOut := genericDynamicMatchOutcome{index: -1}
									var dynSlice []*models.Mock
									if fa < len(snap.ownAll) {
										dynSlice = snap.ownAll[fa:]
										if isReadReq() && isTDSReadPacketBuf(reqBuff) && genericPoolPredominantlyRequestMasked(snap.bgUnf) {
											guardedSkipFn := func(m *models.Mock) bool {
												return skipFn(m) || openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, m)
											}
											dynOut = findDynamicValMatchOutcomeInternalSkipping(ctx, dynSlice, reqBuff, mockDb, dynBaseOpts, logger, true, false, guardedSkipFn)
										} else {
											dynOut = findDynamicValMatchOutcomeInternalSkipping(ctx, dynSlice, reqBuff, mockDb, dynBaseOpts, logger, true, false, skipFn)
											if dynOut.index != -1 && openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, dynSlice[dynOut.index]) {
												guardedSkipFn := func(m *models.Mock) bool {
													return skipFn(m) || openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, m)
												}
												dynOut = findDynamicValMatchOutcomeInternalSkipping(ctx, dynSlice, reqBuff, mockDb, dynBaseOpts, logger, true, false, guardedSkipFn)
											}
										}
									}
									if dynOut.index != -1 {
										matched := dynSlice[dynOut.index]
										if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
											markRefused(&refused, matched)
											if snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											}
											continue
										}
										responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
										copy(responseMock, matched.Spec.GenericResponses)
										responseMock = rewriteAMQP091ResponseChannel(matched.Spec.GenericRequests, reqBuff, responseMock)
										updatedMock := *matched
										updatedMock.TestModeInfo.IsFiltered = false
										updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
										if err := ctx.Err(); err != nil {
											return false, nil, err
										}
										if !consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
											snap.markGone(matched)
											markRefused(&refused, matched)
											if snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											} else if !snap.nonExact {
												echo.invalidateStagedSnapshot(snapScopeKey, gen)
											}
											continue
										}
										snap.markGone(matched)
										stateServed(ctx, matched, reqBuff)
										if len(dynOut.bindings) > 0 {
											recordGenericDynamicBindings(mockDb, dynOut)
										}
										noteGenericDynamicValServe(logger, mockDb, updatedMock.Name, dynOut)
										return true, responseMock, nil
									}
									// Default mode outside any open test (at
									// app start or between tests, mapped or
									// unmapped): an equal write sent once more
									// than recorded repeats its last own answer
									// with one notice, matching the released version and the
									// slow path. Inside an open test, refusal
									// holds (ruling 15).
									if snap.nonExact && genericIsNonExactWindowClosed(mockDb) {
										responseMock := make([]models.Payload, len(lastOwn.Spec.GenericResponses))
										copy(responseMock, lastOwn.Spec.GenericResponses)
										responseMock = rewriteAMQP091ResponseChannel(lastOwn.Spec.GenericRequests, reqBuff, responseMock)
										stateServed(ctx, lastOwn, reqBuff)
										noteGenericOutsideEqualWriteRepeat(logger, mockDb, genericOutsideWriteShape(reqBuff), lastOwn.Name)
										logger.Debug("Repeated equal write outside test answered from own last recording", zap.String("Mock", lastOwn.Name))
										return true, responseMock, nil
									}
									// A byte-equal write with a bare receipt is
									// always confirmed and repeatable without
									// stealing any marked sibling.
									if lastOwn != nil && len(lastOwn.Spec.GenericResponses) > 0 && !models.IsMessageDelivery(lastOwn) && genericMockIsBareReceipt(lastOwn) {
										responseMock := make([]models.Payload, len(lastOwn.Spec.GenericResponses))
										copy(responseMock, lastOwn.Spec.GenericResponses)
										responseMock = rewriteAMQP091ResponseChannel(lastOwn.Spec.GenericRequests, reqBuff, responseMock)
										stateServed(ctx, lastOwn, reqBuff)
										logger.Debug("Repeated equal bare-receipt write confirmed from own last recording", zap.String("Mock", lastOwn.Name))
										return true, responseMock, nil
									}
									// Unconfirmed AMQP no-reply publishes and
									// pure AMQP heartbeats never close the
									// connection on Door (b) repeat; fall
									// through to their fallback handlers.
									if !isAMQP091NoReplyLiveCall(reqBuff, mode.amqpConfirmed) && !isAMQP091PureHeartbeat(reqBuff) {
										return false, nil, nil
									}
								}
							}

							// Door (c): unused background literal exact O(1).
							if isReadReq() {
								// For SQL Server TDS reads whose recorded packets vary
								// RESETCONNECTION (0x08/0x10) across pooled connections
								// (e.g. #1 has 0x08 -> bgUnfSingle, #2/#3 have 0x00 ->
								// bgUnfMulti), unify them under normalized TDS poll
								// stepping BEFORE raw bgUnfSingle lookup so calls 4..5
								// repeat #3 instead of reverting to #1.
								if !mockReplay && len(snap.bgUnf) >= 2 && len(reqBuff) > 0 && len(reqBuff[0]) >= 8 &&
									(reqBuff[0][0] == 0x01 || reqBuff[0][0] == 0x03 || reqBuff[0][0] == 0x0e) {
									if !dynBaseOptsReady {
										dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
										dynBaseOptsReady = true
									}
									if bgNorm, bgNormDiff, bgNormClaimed := findNormalizedBgReadPollWithDB(ctx, mockDb, snap.bgUnf, reqBuff, dynBaseOpts, refused, nil, true); bgNorm != nil && bgNormDiff {
										if err := ctx.Err(); err != nil {
											return false, nil, err
										}
										if !genericFinalMayServe(mockDb, bgNorm, reqBuff, nil) {
											markRefused(&refused, bgNorm)
											if snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											}
											continue
										}
										responseMock := make([]models.Payload, len(bgNorm.Spec.GenericResponses))
										copy(responseMock, bgNorm.Spec.GenericResponses)
										if bgNormClaimed {
											markGenericAnswerUsedOnStore(serving, mockDb, bgNorm)
											noteGenericBgServed(logger, mockDb, bgNorm)
										}
										stateServed(ctx, bgNorm, reqBuff)
										logger.Debug("Background TDS poll read mock found for generic request", zap.String("Mock", bgNorm.Name))
										return true, responseMock, nil
									}
								}
								if matched, answersDiffer, newlyClaimed := snap.pickLiteralBgRead(mockDb, reqKey, sentReq, reqBuff, refused, nowClock, mockReplay); matched != nil && answersDiffer {
									if err := ctx.Err(); err != nil {
										return false, nil, err
									}
									responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
									copy(responseMock, matched.Spec.GenericResponses)
									if newlyClaimed {
										markGenericAnswerUsedOnStore(serving, mockDb, matched)
										noteGenericBgServed(logger, mockDb, matched)
									}
									stateServed(ctx, matched, reqBuff)
									logger.Debug("Background poll read mock found for generic request", zap.String("Mock", matched.Name))
									return true, responseMock, nil
								}
							}
							var doorCSkipped map[any]struct{}
							for {
								skipMap := refused
								if doorCSkipped != nil {
									skipMap = doorCSkipped
								}
								matched := snap.pickLiteral(snap.bgUnfSingle, snap.bgUnfMulti, reqKey, sentReq, skipMap)
								if matched == nil {
									break
								}
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
								copy(responseMock, matched.Spec.GenericResponses)
								updatedMock := *matched
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								repeatableBgRead := isGenericRepeatableBgRead(matched, isReadReq(), genericOutsideMockBelongsToNoTest(mockDb, matched))
								var consumed bool
								if !repeatableBgRead || !wasBgMockOrReadKeyServed(mockDb, matched, genericBgLiteralReadKey(reqKey)) {
									consumed = consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false)
								}
								if !consumed && !repeatableBgRead {
									if doorCSkipped == nil {
										doorCSkipped = make(map[any]struct{}, len(refused)+1)
										for k := range refused {
											doorCSkipped[k] = struct{}{}
										}
									}
									markRefused(&doorCSkipped, matched)
									bgClaimLost = append(bgClaimLost, matched)
									continue
								}
								if consumed {
									noteGenericBgServed(logger, mockDb, matched)
									if repeatableBgRead {
										noteBgReadKeyServed(mockDb, genericBgLiteralReadKey(reqKey))
									}
								}
								if !repeatableBgRead && shouldMarkBgGoneInSnap(mockDb, matched) {
									snap.markGone(matched)
								}
								stateServed(ctx, matched, reqBuff)
								logger.Debug("Background mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
								return true, responseMock, nil
							}
							// exact recorded between-tests
							// calls (reads and writes) from pauses not staged in
							// resident bgUnf (e.g. pauses 3..9 while test 2 is
							// open) resolve O(1) via RecordedSetByKeys; never
							// serves another test's own recording.
							if !mockReplay {
								if diskM, diskClaimed := findGenericRecordedSetExactOutside(ctx, mockDb, reqBuff, isReadReq(), refused); diskM != nil {
									if err := ctx.Err(); err != nil {
										if !isReadReq() && diskClaimed {
											unclaimOutsideServedOnDB(mockDb, diskM)
										}
										return false, nil, err
									}
									responseMock := make([]models.Payload, len(diskM.Spec.GenericResponses))
									copy(responseMock, diskM.Spec.GenericResponses)
									responseMock = rewriteAMQP091ResponseChannel(diskM.Spec.GenericRequests, reqBuff, responseMock)
									if diskClaimed {
										markGenericAnswerUsedOnStore(serving, mockDb, diskM)
										markOutsideServedOnDB(mockDb, diskM)
										noteGenericBgServed(logger, mockDb, diskM)
									}
									stateServed(ctx, diskM, reqBuff)
									return true, responseMock, nil
								}
							}

							// Door (c2): equal spent start-up/background repeat.
							if spentBg := genericSpentBackgroundCached(mockDb); len(spentBg) > 0 || len(bgClaimLost) > 0 {
								revSpent := make([]*models.Mock, 0, len(spentBg)+len(bgClaimLost))
								var seenSpentC2 map[*models.Mock]struct{}
								if len(bgClaimLost) > 0 {
									seenSpentC2 = make(map[*models.Mock]struct{}, len(spentBg)+len(bgClaimLost))
								}
								appendSpentC2 := func(m *models.Mock) {
									if m == nil || models.IsMessageDelivery(m) || hasGenericMorePagesMark(m.Spec.GenericResponses) {
										return
									}
									if m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimePerTest {
										return
									}
									if isRefusedMock(refused, m) {
										return
									}
									if seenSpentC2 != nil {
										if _, dup := seenSpentC2[m]; dup {
											return
										}
										seenSpentC2[m] = struct{}{}
									}
									revSpent = append(revSpent, m)
								}
								for i := len(spentBg) - 1; i >= 0; i-- {
									appendSpentC2(spentBg[i])
								}
								for i := len(bgClaimLost) - 1; i >= 0; i-- {
									appendSpentC2(bgClaimLost[i])
								}
								if sIdx, sMask := findExactMatchOutcome(revSpent, reqBuff, true); sIdx != -1 && !sMask {
									matched := revSpent[sIdx]
									_, _, faCheck, fbCheck := snap.cursors()
									if mockReplay || !deferLiteralExactForClockShift(matched, reqBuff, nowClock) || (faCheck >= len(snap.ownAll) && fbCheck >= len(snap.bgUnf)) {
										isNoReplyPub := false
										if raw, ok := recordedPayloadsBytes(matched.Spec.GenericRequests, maxGenericDynamicValBytes); ok {
											if _, _, allNoReply := extractAMQP091NoReplyUnits(raw, nil); allNoReply && isAMQPResponseHeartbeatOrEmpty(matched.Spec.GenericResponses) {
												isNoReplyPub = true
											}
										}
										if !isNoReplyPub {
											responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
											copy(responseMock, matched.Spec.GenericResponses)
											responseMock = rewriteAMQP091ResponseChannel(matched.Spec.GenericRequests, reqBuff, responseMock)
											stateServed(ctx, matched, reqBuff)
											noteGenericSpentBgRepeat(logger, mockDb, matched.Name)
											return true, responseMock, nil
										}
									}
								}
							}

							// Door (a/c masked): O(1) masked exact matches.
							if maskedFiltered != nil {
								if !dynBaseOptsReady {
									dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
									dynBaseOptsReady = true
								}
								if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, maskedFiltered) ||
									!genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, nil, maskedFiltered, snap.ownAll, dynBaseOpts) {
									maskedFiltered = nil
								}
							}
							if maskedFiltered != nil {
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								responseMock := make([]models.Payload, len(maskedFiltered.Spec.GenericResponses))
								copy(responseMock, maskedFiltered.Spec.GenericResponses)
								updatedMock := *maskedFiltered
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if !genericFinalMayServe(mockDb, maskedFiltered, reqBuff, nil) {
									markRefused(&refused, maskedFiltered)
									if snapRetries < maxNonExactSnapRetries {
										snapRetries++
										attempt = 0
									}
									continue
								}
								if !consumeOwnAndRecordLive(serving, mockDb, maskedFiltered, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
									snap.markGone(maskedFiltered)
									markRefused(&refused, maskedFiltered)
									if snapRetries < maxNonExactSnapRetries {
										snapRetries++
										attempt = 0
									} else if !snap.nonExact {
										echo.invalidateStagedSnapshot(snapScopeKey, gen)
									}
									continue
								}
								snap.markGone(maskedFiltered)
								stateServed(ctx, maskedFiltered, reqBuff)
								noteGenericMaskedServe(logger, mockDb, updatedMock.Name)
								noteGenericMarkedFieldDiff(mockDb, maskedFiltered, reqBuff, 1, 1)
								return true, responseMock, nil
							}
							if maskedOwnUnf != nil {
								if !dynBaseOptsReady {
									dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
									dynBaseOptsReady = true
								}
								if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, maskedOwnUnf) ||
									!genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, nil, maskedOwnUnf, snap.ownAll, dynBaseOpts) {
									maskedOwnUnf = nil
								}
							}
							if maskedOwnUnf != nil {
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								responseMock := make([]models.Payload, len(maskedOwnUnf.Spec.GenericResponses))
								copy(responseMock, maskedOwnUnf.Spec.GenericResponses)
								updatedMock := *maskedOwnUnf
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if !genericFinalMayServe(mockDb, maskedOwnUnf, reqBuff, nil) {
									markRefused(&refused, maskedOwnUnf)
									if snapRetries < maxNonExactSnapRetries {
										snapRetries++
										attempt = 0
									}
									continue
								}
								if !consumeOwnAndRecordLive(serving, mockDb, maskedOwnUnf, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
									snap.markGone(maskedOwnUnf)
									markRefused(&refused, maskedOwnUnf)
									if snapRetries < maxNonExactSnapRetries {
										snapRetries++
										attempt = 0
									} else if !snap.nonExact {
										echo.invalidateStagedSnapshot(snapScopeKey, gen)
									}
									continue
								}
								snap.markGone(maskedOwnUnf)
								stateServed(ctx, maskedOwnUnf, reqBuff)
								noteGenericMaskedServe(logger, mockDb, updatedMock.Name)
								noteGenericMarkedFieldDiff(mockDb, maskedOwnUnf, reqBuff, 1, 1)
								return true, responseMock, nil
							}
							if !mockReplay {
								if maskedBg := pickStagedMasked("open_gen_bk", snap.bgUnf, snap.maskedBgUnfByPiece, snap.maskedBgUnfFall, snap.maskedBgUnfAll, snap.maskedBgPieceMask, snap.hasNoiseBgUnf, len(snap.bgUnf)); maskedBg != nil {
									if !dynBaseOptsReady {
										dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
										dynBaseOptsReady = true
									}
									if genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, maskedBg, reqBuff, nil, dynBaseOpts) ||
										!genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, nil, maskedBg, snap.bgUnf, dynBaseOpts) {
										maskedBg = nil
									}
									if maskedBg != nil {
										if err := ctx.Err(); err != nil {
											return false, nil, err
										}
										responseMock := make([]models.Payload, len(maskedBg.Spec.GenericResponses))
										copy(responseMock, maskedBg.Spec.GenericResponses)
										updatedMock := *maskedBg
										updatedMock.TestModeInfo.IsFiltered = false
										updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
										if !genericFinalMayServe(mockDb, maskedBg, reqBuff, nil) {
											markRefused(&refused, maskedBg)
											if snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											}
											continue
										}
										if !consumeGenericMock(serving, mockDb, maskedBg, &updatedMock, useOutsidePool, false) {
											if shouldMarkBgGoneInSnap(mockDb, maskedBg) {
												snap.markGone(maskedBg)
											}
											markRefused(&refused, maskedBg)
											if snap.nonExact && snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											} else if !snap.nonExact {
												echo.invalidateStagedSnapshot(snapScopeKey, gen)
											}
											continue
										}
										if shouldMarkBgGoneInSnap(mockDb, maskedBg) {
											snap.markGone(maskedBg)
										}
										stateServed(ctx, maskedBg, reqBuff)
										noteGenericBgServed(logger, mockDb, maskedBg)
										noteGenericMaskedServe(logger, mockDb, updatedMock.Name)
										noteGenericMarkedFieldDiff(mockDb, maskedBg, reqBuff, 1, 1)
										return true, responseMock, nil
									}
								}
							}
							if mockReplay {
								if isAMQP091PureHeartbeat(reqBuff) {
									return true, amqp091HeartbeatPayload(), nil
								}
								return false, nil, nil
							}

							// Door (d): zero-copy forward-cursor dynamicval lookup
							// over merged ownAll (identical cross-tier ranking to
							// slow path), then bgUnf.
							if !dynBaseOptsReady {
								dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
								dynBaseOptsReady = true
							}
							skipFn := func(m *models.Mock) bool {
								return snap.isGone(m) || isRefusedMock(refused, m)
							}
							_, _, fa, fb := snap.cursors()
							// Normalized-equal read doors BEFORE Door (d) &
							// ColdCacheReadPool, preserving strict door order:
							// (a) unused own -> (b) answered own (checking next
							// unused same recorded call first) ->
							// (c) unused background -> (c2) spent background.
							if isReadReq() {
								if fa < len(snap.ownAll) {
									if ownNorm, okOwn := snap.findNormalizedReadMatch(reqBuff, fa, dynBaseOpts, refused); okOwn {
										responseMock := make([]models.Payload, len(ownNorm.Spec.GenericResponses))
										copy(responseMock, ownNorm.Spec.GenericResponses)
										responseMock = rewriteAMQP091ResponseChannel(ownNorm.Spec.GenericRequests, reqBuff, responseMock)
										updatedMock := *ownNorm
										updatedMock.TestModeInfo.IsFiltered = false
										updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
										if err := ctx.Err(); err != nil {
											return false, nil, err
										}
										if !genericFinalMayServe(mockDb, ownNorm, reqBuff, nil) {
											markRefused(&refused, ownNorm)
											if snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											}
											continue
										}
										if !consumeOwnAndRecordLive(serving, mockDb, ownNorm, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
											snap.markGone(ownNorm)
											markRefused(&refused, ownNorm)
											if snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											} else if !snap.nonExact {
												echo.invalidateStagedSnapshot(snapScopeKey, gen)
											}
											continue
										}
										snap.markGone(ownNorm)
										stateServed(ctx, ownNorm, reqBuff)
										noteClickHouseNormalizedServe(logger, mockDb, updatedMock.Name, ownNorm.Spec.GenericRequests, reqBuff)
										return true, responseMock, nil
									}
								}
								if ansOwn, okAns := findNormalizedAnsweredOwnRead(mockDb, reqBuff, dynBaseOpts); okAns {
									if fa < len(snap.ownAll) {
										if nextOwn := snap.findNextUnusedSameRecordedCall(ansOwn, fa, refused); nextOwn != nil {
											if !genericFinalMayServe(mockDb, nextOwn, reqBuff, nil) {
												markRefused(&refused, nextOwn)
												if snapRetries < maxNonExactSnapRetries {
													snapRetries++
													attempt = 0
												}
												continue
											}
											responseMock := make([]models.Payload, len(nextOwn.Spec.GenericResponses))
											copy(responseMock, nextOwn.Spec.GenericResponses)
											responseMock = rewriteAMQP091ResponseChannel(nextOwn.Spec.GenericRequests, reqBuff, responseMock)
											updatedMock := *nextOwn
											updatedMock.TestModeInfo.IsFiltered = false
											updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
											if err := ctx.Err(); err != nil {
												return false, nil, err
											}
											if !consumeOwnAndRecordLive(serving, mockDb, nextOwn, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
												snap.markGone(nextOwn)
												markRefused(&refused, nextOwn)
												if snapRetries < maxNonExactSnapRetries {
													snapRetries++
													attempt = 0
												} else if !snap.nonExact {
													echo.invalidateStagedSnapshot(snapScopeKey, gen)
												}
												continue
											}
											snap.markGone(nextOwn)
											stateServed(ctx, nextOwn, reqBuff)
											return true, responseMock, nil
										}
									}
									responseMock := make([]models.Payload, len(ansOwn.Spec.GenericResponses))
									copy(responseMock, ansOwn.Spec.GenericResponses)
									responseMock = rewriteAMQP091ResponseChannel(ansOwn.Spec.GenericRequests, reqBuff, responseMock)
									stateServed(ctx, ansOwn, reqBuff)
									noteClickHouseNormalizedServe(logger, mockDb, ansOwn.Name, ansOwn.Spec.GenericRequests, reqBuff)
									return true, responseMock, nil
								}
								if fb < len(snap.bgUnf) {
									if bgNorm, bgNormDiff, bgNormClaimed := findNormalizedBgReadPollWithDB(ctx, mockDb, snap.bgUnf, reqBuff, dynBaseOpts, refused, skipFn, true); bgNorm != nil {
										responseMock := make([]models.Payload, len(bgNorm.Spec.GenericResponses))
										copy(responseMock, bgNorm.Spec.GenericResponses)
										responseMock = rewriteAMQP091ResponseChannel(bgNorm.Spec.GenericRequests, reqBuff, responseMock)
										if err := ctx.Err(); err != nil {
											return false, nil, err
										}
										if bgNormDiff {
											if bgNormClaimed {
												markGenericAnswerUsedOnStore(serving, mockDb, bgNorm)
												noteGenericBgServed(logger, mockDb, bgNorm)
											}
											stateServed(ctx, bgNorm, reqBuff)
											noteClickHouseNormalizedServe(logger, mockDb, bgNorm.Name, bgNorm.Spec.GenericRequests, reqBuff)
											return true, responseMock, nil
										}
										updatedMock := *bgNorm
										updatedMock.TestModeInfo.IsFiltered = false
										updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
										repeatableBgNorm := isGenericRepeatableBgRead(bgNorm, isReadReq(), genericOutsideMockBelongsToNoTest(mockDb, bgNorm))
										var bgNormReadKey genericBgReadReqServedKey
										if repeatableBgNorm {
											bgNormReadKey = genericBgNormalizedReadKey(reqBuff, reqKey)
										}
										var consumedBgNorm bool
										if !repeatableBgNorm || !wasBgMockOrReadKeyServed(mockDb, bgNorm, bgNormReadKey) {
											if !genericFinalMayServe(mockDb, bgNorm, reqBuff, nil) {
												markRefused(&refused, bgNorm)
												if snapRetries < maxNonExactSnapRetries {
													snapRetries++
													attempt = 0
												}
												continue
											}
											consumedBgNorm = consumeGenericMock(serving, mockDb, bgNorm, &updatedMock, useOutsidePool, false)
										}
										if !consumedBgNorm && !repeatableBgNorm {
											if shouldMarkBgGoneInSnap(mockDb, bgNorm) {
												snap.markGone(bgNorm)
											}
											markRefused(&refused, bgNorm)
											if snap.nonExact && snapRetries < maxNonExactSnapRetries {
												snapRetries++
												attempt = 0
											} else if !snap.nonExact {
												echo.invalidateStagedSnapshot(snapScopeKey, gen)
											}
											continue
										}
										if !repeatableBgNorm && shouldMarkBgGoneInSnap(mockDb, bgNorm) {
											snap.markGone(bgNorm)
										}
										stateServed(ctx, bgNorm, reqBuff)
										noteClickHouseNormalizedServe(logger, mockDb, updatedMock.Name, bgNorm.Spec.GenericRequests, reqBuff)
										if consumedBgNorm {
											noteGenericBgServed(logger, mockDb, bgNorm)
											if repeatableBgNorm {
												noteBgReadKeyServed(mockDb, bgNormReadKey)
											}
										}
										return true, responseMock, nil
									}
								}
								if exactBg, okBg := findExactSpentBackgroundRead(mockDb, reqBuff, dynBaseOpts, refused); okBg && (!deferLiteralExactForClockShift(exactBg, reqBuff, nowClock) || (fa >= len(snap.ownAll) && fb >= len(snap.bgUnf))) {
									responseMock := make([]models.Payload, len(exactBg.Spec.GenericResponses))
									copy(responseMock, exactBg.Spec.GenericResponses)
									responseMock = rewriteAMQP091ResponseChannel(exactBg.Spec.GenericRequests, reqBuff, responseMock)
									stateServed(ctx, exactBg, reqBuff)
									noteGenericSpentBgRepeat(logger, mockDb, exactBg.Name)
									return true, responseMock, nil
								}
							}
							var matched *models.Mock
							var dynOut genericDynamicMatchOutcome
							inBg := false
							echoState, echoEp, echoScope, echoHasScope := getGenericDynamicEcho(mockDb)
							nonExactWrite := genericIsNonExactRealStore(mockDb) && isGenericOutsideWriteRequest(mockDb, reqBuff)
							nonExactClosedWrite := nonExactWrite && genericIsNonExactWindowClosed(mockDb)
							var nonExactOutsideSet map[*models.Mock]bool
							var nonExactOutsideBg []*models.Mock
							if nonExactWrite {
								nonExactOutsideSet, nonExactOutsideBg = snap.nonExactOutsidePartition(mockDb)
							}
							ownSkipFn := skipFn
							if nonExactClosedWrite {
								ownSkipFn = func(m *models.Mock) bool {
									if skipFn(m) || nonExactOutsideSet[m] {
										return true
									}
									return !isNonExactClosedWindowOwnCandidate(mockDb, m)
								}
							} else if len(nonExactOutsideSet) > 0 {
								ownSkipFn = func(m *models.Mock) bool {
									return skipFn(m) || nonExactOutsideSet[m]
								}
							}
							runOwnWriteDyn := func() {
								if fa >= len(snap.ownAll) {
									return
								}
								effOwnSkipFn := ownSkipFn
								if isReadReq() && isTDSReadPacketBuf(reqBuff) && genericPoolPredominantlyRequestMasked(snap.bgUnf) {
									anyOwnUnblocked := false
									for _, cand := range snap.ownAll[fa:] {
										if !ownSkipFn(cand) && !openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, cand) {
											anyOwnUnblocked = true
											break
										}
									}
									if !anyOwnUnblocked {
										return
									}
									effOwnSkipFn = func(m *models.Mock) bool {
										return ownSkipFn(m) || openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, m)
									}
								}
								ownDynSlice := snap.ownAll[fa:]
								ownDynHint := snap.ownLeafHint(fa, echoState, echoEp)
								if isReadReq() && len(ownDynSlice) > genericBodyKeyMinPoolSize && (len(reqBuff) == 0 || !isTDSHandshakeRawStrict(reqBuff[0])) {
									if narrowedOwn, okOwn := narrowGenericCandidatesByBodyKeyWithOpts(ctx, logger, mockDb, "snap_own_dyn", snap.ownAll, reqBuff, false, nil, dynBaseOpts); okOwn {
										if len(narrowedOwn) == 0 {
											return
										}
										ownDynSlice = narrowedOwn
										ownDynHint = nil
									}
								}
								dynOut = findDynamicValMatchOutcomeWithOptsSkippingBucket(ctx, ownDynSlice, reqBuff, mockDb, dynBaseOpts, logger, !snap.hasUnmaskedOwn, effOwnSkipFn, ownDynHint)
								if dynOut.index != -1 {
									cand := ownDynSlice[dynOut.index]
									if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, cand) {
										guardedOwnSkip := func(m *models.Mock) bool {
											return effOwnSkipFn(m) || openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, m)
										}
										dynOut = findDynamicValMatchOutcomeWithOptsSkippingBucket(ctx, ownDynSlice, reqBuff, mockDb, dynBaseOpts, logger, !snap.hasUnmaskedOwn, guardedOwnSkip, nil)
										if dynOut.index != -1 {
											matched = ownDynSlice[dynOut.index]
										}
									} else {
										matched = cand
									}
								}
							}
							runOwnWriteDyn()
							bgSnapRefuse := false
							bgReadSnapRefuse := false
							openReadBKRefusedFast := false
							isTDSHandshakeOpenReq := !mockReplay && len(reqBuff) > 0 && isTDSHandshakeRawStrict(reqBuff[0])
							if matched == nil && isTDSHandshakeOpenReq {
								if total := totalBytes(reqBuff); total >= 8 && total <= 64*1024 {
									hsRaw := joinChunksBounded(reqBuff, total)
									skipRefusedHS := func(m *models.Mock) bool { return isRefusedMock(refused, m) }
									var hm *models.Mock
									switch hsRaw[0] {
									case 0x10:
										hm = matchTDSLogin7MockInList(snap.tdsLogin7, hsRaw, skipFn)
										if hm == nil {
											hm = matchTDSLogin7MockInList(snap.tdsLogin7, hsRaw, skipRefusedHS)
										}
										if hm == nil {
											if spentBg := integrations.SpentBackground(mockDb, models.GENERIC); len(spentBg) > 0 {
												hm = matchTDSLogin7MockInList(spentBg, hsRaw, skipRefusedHS)
											}
										}
										if hm == nil {
											hm = lookupGenericTDSHandshakeCache(ctx, mockDb, 0x10, hsRaw, skipRefusedHS)
										}
									case 0x12:
										hm = matchTDSPreloginMockInList(snap.tdsPrelogin, hsRaw, skipFn)
										if hm == nil {
											hm = matchTDSPreloginMockInList(snap.tdsPrelogin, hsRaw, skipRefusedHS)
										}
										if hm == nil {
											if spentBg := integrations.SpentBackground(mockDb, models.GENERIC); len(spentBg) > 0 {
												hm = matchTDSPreloginMockInList(spentBg, hsRaw, skipRefusedHS)
											}
										}
										if hm == nil {
											hm = lookupGenericTDSHandshakeCache(ctx, mockDb, 0x12, hsRaw, skipRefusedHS)
										}
									}
									if hm != nil {
										rememberGenericTDSHandshake(mockDb, hm)
										matched = hm
										inBg = true
									} else if !outside && !integrations.OutsideTestView(mockDb) {
										if okCold, coldResp := tryMatchColdCacheRead(ctx, logger, reqBuff, mockDb, dynBaseOpts); okCold {
											return true, coldResp, nil
										}
										if isTDSHandshakeRawStrict(hsRaw) && !hasPayloadHook() {
											return false, nil, nil
										}
									}
								}
							}
							if matched == nil && (nonExactClosedWrite || len(nonExactOutsideBg) > 0 || fb < len(snap.bgUnf) || isGenericOutsideWriteRequest(mockDb, reqBuff)) {
								if isGenericOutsideWriteRequest(mockDb, reqBuff) {
									bgPool := snap.bgUnf
									if len(nonExactOutsideBg) > 0 {
										bgPool = make([]*models.Mock, 0, len(nonExactOutsideBg)+len(snap.bgUnf))
										bgPool = append(bgPool, nonExactOutsideBg...)
										bgPool = append(bgPool, snap.bgUnf...)
									}
									if len(bgPool) > 0 || len(integrations.SpentBackground(mockDb, models.GENERIC)) > 0 {
										bgClaimEcho, bgClaimEp, _, _ := getGenericDynamicEcho(mockDb)
										bgClaimEp = outsideWriteClaimEpoch(mockDb, bgClaimEp)
										bgWriteCtx, sbeBgClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
											if ctx != nil && ctx.Err() != nil {
												return false
											}
											if !genericFinalMayServe(mockDb, cand, reqBuff, nil) {
												return false
											}
											if !tryClaimOutsideServedOnDB(mockDb, cand) {
												return false
											}
											if bgClaimEcho != nil && !bgClaimEcho.tryClaimOutsideWrite(bgClaimEp, genericRefusedKey(cand)) {
												unclaimOutsideServedOnDB(mockDb, cand)
												return false
											}
											upd := *cand
											upd.TestModeInfo.IsFiltered = false
											upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
											if !consumeGenericMock(serving, mockDb, cand, &upd, useOutsidePool, false) {
												if bgClaimEcho != nil {
													bgClaimEcho.releaseOutsideWriteClaim(bgClaimEp, genericRefusedKey(cand))
												}
												unclaimOutsideServedOnDB(mockDb, cand)
												if nonExactWrite || shouldMarkBgGoneInSnap(mockDb, cand) {
													snap.markGone(cand)
												}
												return false
											}
											if nonExactWrite || shouldMarkBgGoneInSnap(mockDb, cand) {
												snap.markGone(cand)
											}
											markOutsideServedOnDB(mockDb, cand)
											noteGenericBgServed(logger, mockDb, cand)
											return true
										})
										bgMatched, bgExhausted, bgRefusePause, _, bgBindings, bgScope, bgHasScope := matchOutsideChangedWritePool(bgWriteCtx, logger, mockDb, reqBuff, bgPool, true, "open_snap", formatNonExactExtraTag(len(nonExactOutsideBg)), refused, nil, dynBaseOpts)
										if err := ctx.Err(); err != nil {
											return false, nil, err
										}
										if sbeBgClaim.claimed != nil && sbeBgClaim.claimed == bgMatched {
											bgExhausted = true
											if bgClaimEcho != nil && bgHasScope && len(bgBindings) > 0 {
												bgClaimEcho.recordBindings(bgClaimEp, bgScope, bgBindings)
											}
										}
										if bgRefusePause {
											if !isGenericNoReplyPublish(reqBuff, mode.amqpConfirmed) {
												bgSnapRefuse = true
											}
										} else if bgMatched != nil {
											if err := ctx.Err(); err != nil {
												return false, nil, err
											}
											if !genericFinalMayServe(mockDb, bgMatched, reqBuff, nil) {
												markRefused(&refused, bgMatched)
												if snapRetries < maxNonExactSnapRetries {
													snapRetries++
													attempt = 0
												}
												continue
											}
											if !bgExhausted && len(reqBuff) > 0 && len(reqBuff[0]) >= 8 && (reqBuff[0][0] == 0x01 || reqBuff[0][0] == 0x03) && genericMockInFuturePause(mockDb, bgMatched) {
												bgExhausted = true
											}
											var claimEcho *genericDynamicEchoState
											var claimEp uint64
											if !bgExhausted {
												claimEcho, claimEp, _, _ = getGenericDynamicEcho(mockDb)
												claimEp = outsideWriteClaimEpoch(mockDb, claimEp)
												claimedOK := tryClaimOutsideServedOnDB(mockDb, bgMatched)
												if claimedOK && claimEcho != nil && !claimEcho.tryClaimOutsideWrite(claimEp, genericRefusedKey(bgMatched)) {
													unclaimOutsideServedOnDB(mockDb, bgMatched)
													claimedOK = false
												}
												if !claimedOK {
													if snapRetries < maxNonExactSnapRetries {
														snapRetries++
														attempt = 0
														continue
													}
													markRefused(&refused, bgMatched)
													continue
												}
											}
											responseMock := make([]models.Payload, len(bgMatched.Spec.GenericResponses))
											copy(responseMock, bgMatched.Spec.GenericResponses)
											responseMock = rewriteAMQP091ResponseChannel(bgMatched.Spec.GenericRequests, reqBuff, responseMock)
											updatedMock := *bgMatched
											updatedMock.TestModeInfo.IsFiltered = false
											updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
											if !bgExhausted {
												consumed := consumeGenericMock(serving, mockDb, bgMatched, &updatedMock, useOutsidePool, false)
												if !consumed {
													if claimEcho != nil {
														claimEcho.releaseOutsideWriteClaim(claimEp, genericRefusedKey(bgMatched))
													}
													unclaimOutsideServedOnDB(mockDb, bgMatched)
													if nonExactWrite || shouldMarkBgGoneInSnap(mockDb, bgMatched) {
														snap.markGone(bgMatched)
													}
													markOutsideServedOnDB(mockDb, bgMatched)
													if snapRetries < maxNonExactSnapRetries {
														snapRetries++
														attempt = 0
													} else {
														markRefused(&refused, bgMatched)
														if !snap.nonExact {
															echo.invalidateStagedSnapshot(snapScopeKey, gen)
														}
													}
													continue
												}
												if nonExactWrite || shouldMarkBgGoneInSnap(mockDb, bgMatched) {
													snap.markGone(bgMatched)
												}
												markOutsideServedOnDB(mockDb, bgMatched)
												noteGenericBgServed(logger, mockDb, bgMatched)
												if claimEcho != nil && bgHasScope && len(bgBindings) > 0 {
													claimEcho.recordBindings(claimEp, bgScope, bgBindings)
												}
											}
											stateServed(ctx, bgMatched, reqBuff)
											noteGenericOutsideWriteServe(logger, mockDb, genericOutsideWriteShape(reqBuff), updatedMock.Name)
											return true, responseMock, nil
										}
									}
								} else if fb < len(snap.bgUnf) {
									if isReadReq() && !outside && !integrations.OutsideTestView(mockDb) && !mockReplay && isTDSReadPacketBuf(reqBuff) {
										if respOwn, okOwn := tryRepeatAnsweredOwnReadBeforeBg(ctx, logger, serving, mockDb, reqBuff, dynBaseOpts, &openOwnGuard, snap.bgUnf); okOwn {
											return true, respOwn, nil
										}
									}
									openReadRefused := false
									openReadBKDeferred := false
									if isReadReq() && !outside && !integrations.OutsideTestView(mockDb) && !mockReplay && !genericShapeBucketRAMTooSmall(mockDb, len(snap.bgUnf)) {
										if total := totalBytes(reqBuff); total > 0 && total <= maxGenericDynamicValBytes {
											liveRaw := joinChunksBounded(reqBuff, total)
											presentOnly := isTDSReadPacketBuf(reqBuff) && hasOpenTestPresentPauseSchedule(mockDb)
											if isTDSReadPacketBuf(reqBuff) && len(snap.bgUnf) > 0 && !shapeBucketFastPathBypassed() && !genericPoolPredominantlyRequestMasked(snap.bgUnf) {
												rootDB := unwrapGenericBaseDB(mockDb)
												if rootDB == nil {
													rootDB = mockDb
												}
												curP, schedP, hasP := integrations.CurrentPauseIndex(rootDB)
												liveSlotsBK := extractOutsideReadFilterSlots(liveRaw)
												if len(liveSlotsBK) > 0 {
													bkH, bkResp, bkChosen, bkShape, bkDefer, bkRefusedFast := tryGenericBodyKeyOpenTDSRead(ctx, logger, mockDb, reqBuff, liveRaw, liveSlotsBK, snap.bgUnf, snap.ownUnf, refused, dynBaseOpts, presentOnly, curP, schedP, hasP)
													if bkH && bkChosen != nil {
														finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, bkChosen, bkShape, false)
														return true, bkResp, nil
													}
													if bkRefusedFast {
														openReadRefused = true
														bgReadSnapRefuse = true
														openReadBKRefusedFast = true
													} else if bkDefer {
														openReadBKDeferred = true
													}
												}
											}
											if !openReadRefused && !openReadBKDeferred {
												if sbeHandled, sbeResp, sbeChosen, sbeShape := tryGenericShapeBucketOpenRead(ctx, mockDb, reqBuff, liveRaw, snap.bgUnf, snap.ownUnf, refused, dynBaseOpts, presentOnly); sbeHandled {
													if sbeChosen != nil {
														finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, sbeChosen, sbeShape, false)
														return true, sbeResp, nil
													}
													openReadRefused = true
													bgReadSnapRefuse = true
												}
											}
										}
									}
									if !openReadRefused && !openReadBKDeferred {
										if genericExactMatching(mockDb) && isReadReq() && !outside && !integrations.OutsideTestView(mockDb) && !mockReplay && isTDSReadPacketBuf(reqBuff) && hasOpenTestPresentPauseSchedule(mockDb) {
											openReadCtx, sbeReadClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
												if ctx != nil && ctx.Err() != nil {
													return false
												}
												if !genericFinalMayServe(mockDb, cand, reqBuff, nil) {
													return false
												}
												repeatableCand := isGenericRepeatableBgRead(cand, true, genericOutsideMockBelongsToNoTest(mockDb, cand))
												if !tryClaimOutsideServedOnDB(mockDb, cand) {
													return false
												}
												upd := *cand
												upd.TestModeInfo.IsFiltered = false
												upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
												if !consumeGenericMock(serving, mockDb, cand, &upd, useOutsidePool, false) {
													unclaimOutsideServedOnDB(mockDb, cand)
													echo.invalidateStagedSnapshot(snapScopeKey, gen)
													return false
												}
												if !repeatableCand && shouldMarkBgGoneInSnap(mockDb, cand) {
													snap.markGone(cand)
												}
												noteGenericBgServed(logger, mockDb, cand)
												return true
											})
											bgFastRefused := false
											if respRead, chosenRead, shapeKeyRead, shouldConsumeRead, markSecondLookRead, okRead := matchOpenTestOutsideChangedReadWithRefuse(openReadCtx, logger, mockDb, reqBuff, snap.bgUnf, snap.ownUnf, refused, dynBaseOpts, true, &bgFastRefused); okRead {
												if sbeReadClaim.claimed != nil && sbeReadClaim.claimed == chosenRead {
													shouldConsumeRead = false
												}
												if shouldConsumeRead {
													if err := ctx.Err(); err != nil {
														return false, nil, err
													}
													repeatableBgRead := isGenericRepeatableBgRead(chosenRead, true, genericOutsideMockBelongsToNoTest(mockDb, chosenRead))
													if !tryClaimOutsideServedOnDB(mockDb, chosenRead) {
														if repeatableBgRead {
															if repeatableBgReadRetries < maxRepeatableBgReadClaimRetries {
																repeatableBgReadRetries++
																attempt = 0
																continue
															}
															finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, chosenRead, shapeKeyRead, markSecondLookRead)
															return true, respRead, nil
														}
														markRefused(&refused, chosenRead)
														if snap.nonExact && snapRetries < maxNonExactSnapRetries {
															snapRetries++
															attempt = 0
														}
														continue
													}
													if !genericFinalMayServe(mockDb, chosenRead, reqBuff, nil) {
														unclaimOutsideServedOnDB(mockDb, chosenRead)
														markRefused(&refused, chosenRead)
														if snapRetries < maxNonExactSnapRetries {
															snapRetries++
															attempt = 0
														}
														continue
													}
													updatedRead := *chosenRead
													updatedRead.TestModeInfo.IsFiltered = false
													updatedRead.TestModeInfo.SortOrder = pkg.GetNextSortNum()
													if !consumeGenericMock(serving, mockDb, chosenRead, &updatedRead, useOutsidePool, false) {
														unclaimOutsideServedOnDB(mockDb, chosenRead)
														echo.invalidateStagedSnapshot(snapScopeKey, gen)
														markRefused(&refused, chosenRead)
														continue
													}
													if !repeatableBgRead && shouldMarkBgGoneInSnap(mockDb, chosenRead) {
														snap.markGone(chosenRead)
													}
													noteGenericBgServed(logger, mockDb, chosenRead)
												}
												finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, chosenRead, shapeKeyRead, markSecondLookRead)
												return true, respRead, nil
											}
											if bgFastRefused {
												bgReadSnapRefuse = true
											}
										}
										if !bgReadSnapRefuse && !isTDSHandshakeOpenReq {
											bgSnapUsedFn := func(m *models.Mock) bool {
												return wasBgMockServed(mockDb, m) || integrations.IsOutsidePoolUsed(mockDb, m.Name) || isOutsideServedOnDB(mockDb, m)
											}
											bgSnapCands, bgSnapNarrowed := narrowGenericCandidatesByBodyKeyWithOpts(ctx, logger, mockDb, "open_gen_bk", snap.bgUnf, reqBuff, !isReadReq(), bgSnapUsedFn, dynBaseOpts)
											if bgSnapNarrowed {
												if len(bgSnapCands) > 0 {
													dynOut = findDynamicValMatchOutcomeWithOptsSkippingServedBucket(ctx, bgSnapCands, reqBuff, mockDb, dynBaseOpts, logger, false, skipFn, bgSnapUsedFn, nil)
												}
											} else {
												dynOut = findDynamicValMatchOutcomeWithOptsSkippingServedBucket(ctx, snap.bgUnf, reqBuff, mockDb, dynBaseOpts, logger, false, skipFn, bgSnapUsedFn, echoState.bgLeafHint(snap.bgUnf, 0, echoEp, echoScope, echoHasScope))
											}
											if dynOut.index != -1 {
												matched = bgSnapCands[dynOut.index]
												inBg = true
											} else if dynOut.shapeBucketNeverRecorded && isReadReq() && !mockReplay && !outside {
												bgReadSnapRefuse = true
											}
										}
									}
								}
							}
							if matched == nil && bgSnapRefuse && (nonExactClosedWrite || fa >= len(snap.ownAll) || canReturnEarlyOnBgSnapRefuse(mockDb, reqBuff, snap.ownAll[fa:], ownSkipFn, isReadReq())) {
								return false, nil, nil
							}
							// For known reads (including prepared SELECT EXECUTE), prefer an
							// already-answered own read (checking next unused same recorded
							// call first so NEW -> PAID -> PAID answers in order) or a
							// cross-test ColdCacheReadPool exact match BEFORE serving a
							// look-alike recording of another key (except when own unused
							// recording differs only by a same-clock-distance calendar date).
							if isReadReq() {
								if matched == nil || (dynOut.unclear && !dynOut.softDateUnclear && !dynOut.softBoltBookmarks && !dynOut.softCHClientMeta) {
									allowHandshakeUnclear := matched == nil && isGenericOutsideHandshakeOrLoginBuf(reqBuff)
									if dynRead, readOut, okRead := findAnsweredOwnDynamicRead(ctx, mockDb, reqBuff, dynBaseOpts, logger, allowHandshakeUnclear); okRead && !openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, dynRead) {
										if fa < len(snap.ownAll) {
											if nextOwn := snap.findNextUnusedSameRecordedCall(dynRead, fa, refused); nextOwn != nil {
												if !genericFinalMayServe(mockDb, nextOwn, reqBuff, nil) {
													markRefused(&refused, nextOwn)
													if snapRetries < maxNonExactSnapRetries {
														snapRetries++
														attempt = 0
													}
													continue
												}
												responseMock := make([]models.Payload, len(nextOwn.Spec.GenericResponses))
												copy(responseMock, nextOwn.Spec.GenericResponses)
												responseMock = rewriteAMQP091ResponseChannel(nextOwn.Spec.GenericRequests, reqBuff, responseMock)
												updatedMock := *nextOwn
												updatedMock.TestModeInfo.IsFiltered = false
												updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
												if err := ctx.Err(); err != nil {
													return false, nil, err
												}
												if !consumeOwnAndRecordLive(serving, mockDb, nextOwn, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
													snap.markGone(nextOwn)
													markRefused(&refused, nextOwn)
													if snapRetries < maxNonExactSnapRetries {
														snapRetries++
														attempt = 0
													} else if !snap.nonExact {
														echo.invalidateStagedSnapshot(snapScopeKey, gen)
													}
													continue
												}
												snap.markGone(nextOwn)
												stateServed(ctx, nextOwn, reqBuff)
												if len(readOut.bindings) > 0 {
													recordGenericDynamicBindings(mockDb, readOut)
												}
												noteGenericDynamicValServe(logger, mockDb, updatedMock.Name, readOut)
												return true, responseMock, nil
											}
										}
										if genericFinalMayServe(mockDb, dynRead, reqBuff, nil) {
											responseMock := make([]models.Payload, len(dynRead.Spec.GenericResponses))
											copy(responseMock, dynRead.Spec.GenericResponses)
											responseMock = rewriteAMQP091ResponseChannel(dynRead.Spec.GenericRequests, reqBuff, responseMock)
											stateServed(ctx, dynRead, reqBuff)
											if len(readOut.bindings) > 0 {
												recordGenericDynamicBindings(mockDb, readOut)
											}
											noteGenericDynamicValServe(logger, mockDb, dynRead.Name, readOut)
											return true, responseMock, nil
										}
									}
								}
								if matched != nil && !outside && !integrations.OutsideTestView(mockDb) &&
									!dynOut.exactLiteral &&
									(inBg || (!dynOut.hasSameDistDate && !isOwnSameClockDistanceDateFit(matched, reqBuff, dynBaseOpts))) {
									if okCold, coldResp := tryMatchColdCacheRead(ctx, logger, reqBuff, mockDb, dynBaseOpts); okCold {
										return true, coldResp, nil
									}
								}
							}
							if matched != nil {
								responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
								copy(responseMock, matched.Spec.GenericResponses)
								responseMock = rewriteAMQP091ResponseChannel(matched.Spec.GenericRequests, reqBuff, responseMock)
								updatedMock := *matched
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
									markRefused(&refused, matched)
									if snapRetries < maxNonExactSnapRetries {
										snapRetries++
										attempt = 0
									}
									continue
								}
								var consumedOK bool
								isTDSHandshakeOpen := len(reqBuff) > 0 && len(reqBuff[0]) >= 8 && (reqBuff[0][0] == 0x10 || reqBuff[0][0] == 0x12)
								repeatableBgRead := inBg && isGenericRepeatableBgRead(matched, isReadReq() || isTDSHandshakeOpen, isTDSHandshakeOpen || genericOutsideMockBelongsToNoTest(mockDb, matched))
								if inBg && isTDSHandshakeOpen && repeatableBgRead {
									rememberGenericTDSHandshake(mockDb, matched)
									if tryClaimGenericTDSHandshakeConsume(mockDb, matched) {
										if !consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false) {
											markGenericAnswerUsedOnStore(serving, mockDb, matched)
										}
										noteGenericBgServed(logger, mockDb, matched)
									}
									stateServed(ctx, matched, reqBuff)
									return true, responseMock, nil
								}
								if inBg {
									if !repeatableBgRead || !wasBgMockServed(mockDb, matched) {
										consumedOK = consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false)
									}
								} else {
									consumedOK = consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey)
								}
								if !consumedOK && !repeatableBgRead {
									if !inBg || shouldMarkBgGoneInSnap(mockDb, matched) {
										snap.markGone(matched)
									}
									markRefused(&refused, matched)
									if !inBg && isReadReq() {
										if dynRead, readOut, okRead := findAnsweredOwnDynamicRead(ctx, mockDb, reqBuff, dynBaseOpts, logger, isGenericOutsideHandshakeOrLoginBuf(reqBuff)); okRead && !openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, snap.bgUnf, dynRead) {
											if nextOwn := snap.findNextUnusedSameRecordedCall(dynRead, fa, refused); nextOwn == nil && genericFinalMayServe(mockDb, dynRead, reqBuff, nil) {
												respRepeat := make([]models.Payload, len(dynRead.Spec.GenericResponses))
												copy(respRepeat, dynRead.Spec.GenericResponses)
												respRepeat = rewriteAMQP091ResponseChannel(dynRead.Spec.GenericRequests, reqBuff, respRepeat)
												stateServed(ctx, dynRead, reqBuff)
												if len(readOut.bindings) > 0 {
													recordGenericDynamicBindings(mockDb, readOut)
												}
												noteGenericDynamicValServe(logger, mockDb, dynRead.Name, readOut)
												return true, respRepeat, nil
											}
										}
									}
									if snapRetries < maxNonExactSnapRetries {
										snapRetries++
										attempt = 0
									} else if !snap.nonExact {
										echo.invalidateStagedSnapshot(snapScopeKey, gen)
									}
									continue
								}
								if !repeatableBgRead && (!inBg || shouldMarkBgGoneInSnap(mockDb, matched)) {
									snap.markGone(matched)
								}
								stateServed(ctx, matched, reqBuff)
								if inBg && consumedOK {
									noteGenericBgServed(logger, mockDb, matched)
								}
								if len(dynOut.bindings) > 0 {
									recordGenericDynamicBindings(mockDb, dynOut)
								}
								noteGenericDynamicValServe(logger, mockDb, updatedMock.Name, dynOut)
								return true, responseMock, nil
							}

							if matched == nil && !bgReadSnapRefuse && !openReadBKRefusedFast && !outside && !integrations.OutsideTestView(mockDb) && !mockReplay && genericExactMatching(mockDb) && isReadReq() && isTDSReadPacketBuf(reqBuff) {
								if respRead, chosenRead, shapeKeyRead, _, markSecondLookRead, okRead := matchOpenTestOutsideChangedRead(ctx, logger, mockDb, reqBuff, snap.bgUnf, snap.ownUnf, refused, dynBaseOpts, false); okRead {
									if !genericFinalMayServe(mockDb, chosenRead, reqBuff, nil) {
										markRefused(&refused, chosenRead)
										if snapRetries < maxNonExactSnapRetries {
											snapRetries++
											attempt = 0
										}
										continue
									}
									finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, chosenRead, shapeKeyRead, markSecondLookRead)
									return true, respRead, nil
								}
							}

							if matched == nil && bgReadSnapRefuse && !isAMQP091PureHeartbeat(reqBuff) {
								if !outside && !integrations.OutsideTestView(mockDb) && (!isTDSReadPacketBuf(reqBuff) || !genericPoolPredominantlyRequestMasked(snap.bgUnf)) {
									if okCold, coldResp := tryMatchColdCacheRead(ctx, logger, reqBuff, mockDb, dynBaseOpts); okCold {
										return true, coldResp, nil
									}
								}
								return false, nil, nil
							}

							// Fallback to full store read only on Door (d) miss
							// (AMQP no-reply, glued units, spent bg, Last Door,
							// pure heartbeat fallback) — zero cost on normal hits.
							attempt = 0
						}
					}
				}
			}

			var mocks []*models.Mock
			var aheadMocks []*models.Mock
			var err error
			mocks, err = mockDb.GetSessionMocks() //nolint:staticcheck // union of startup+session for non-pool fallback
			if err != nil {
				return false, nil, fmt.Errorf("error while getting session mocks: %w", err)
			}
			attempt++

			var filteredMocks []*models.Mock
			var unfilteredMocks []*models.Mock
			var activeAhead []*models.Mock
			for _, am := range aheadMocks {
				if am == nil || am.Kind != "Generic" {
					continue
				}
				if _, skip := refused[genericRefusedKey(am)]; skip {
					continue
				}
				activeAhead = append(activeAhead, am)
			}

			for _, mock := range mocks {
				if mock == nil || mock.Kind != "Generic" {
					continue
				}
				if _, skip := refused[genericRefusedKey(mock)]; skip {
					continue
				}
				if isAhead(mock) {
					activeAhead = append(activeAhead, mock)
					continue
				}
				if mock.TestModeInfo.IsFiltered && (!exact || !integrations.InBackground(mockDb, mock.Name)) {
					filteredMocks = append(filteredMocks, mock)
				} else {
					unfilteredMocks = append(unfilteredMocks, mock)
				}
			}

			if logger.Core().Enabled(zap.DebugLevel) {
				logger.Debug("List of mocks in the database", zap.Int("Filtered Mocks", len(filteredMocks)), zap.Int("Unfiltered Mocks", len(unfilteredMocks)))
				for i, mock := range filteredMocks {
					logger.Debug("Filtered Mocks", zap.String(fmt.Sprintf("Mock[%d]", i), mock.Name), zap.Int64("sortOrder", mock.TestModeInfo.SortOrder))
				}
				for i, mock := range unfilteredMocks {
					logger.Debug("Unfiltered Mocks", zap.String(fmt.Sprintf("Mock[%d]", i), mock.Name), zap.Int64("sortOrder", mock.TestModeInfo.SortOrder))
				}
			}

			// Outside a test, a next-test ahead recording answers ONLY a
			// literal byte-for-byte identical call (never masked-piece Pass 2);
			// non-exact calls ignore it and fall through to the pool without
			// consuming it.
			if len(activeAhead) > 0 {
				if index := findLiteralExactMatch(activeAhead, reqBuff); index != -1 {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					matched := activeAhead[index]
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, true) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					logger.Debug("Ahead mock matched identically for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}
			}

			if exact {
				// Exact door order:
				// (a) unused own recording that is EQUAL (literal);
				// (b) answered own recording that is EQUAL (repeat: read gets
				// its own last answer; write/opaque is refused, never
				// falling through to background or look-alikes);
				// (c) unused background or start-up recording that is EQUAL;
				// (a/c masked) unused masked exact recording (own before pool);
				// (d) dynamicval app-made or unclear look-alikes.
				var ownUnfiltered []*models.Mock
				var bgUnfiltered []*models.Mock
				inOpenTest := !outside && !integrations.OutsideTestView(mockDb)
				svSlow, exactSlow := integrations.SequenceViewOf(mockDb)
				var schedSlow *models.WindowSchedule
				if inOpenTest && exactSlow && svSlow.Test != "" {
					schedSlow = integrations.RecordedWindowScheduleOf(mockDb)
				}
				for _, m := range unfilteredMocks {
					if integrations.InBackground(mockDb, m.Name) ||
						(!m.TestModeInfo.IsFiltered && !mockReplay && inOpenTest &&
							integrations.IsOutsideEveryTestRecording(mockDb, m) &&
							!isGenericOpenTestOwnSessionMock(mockDb, svSlow, exactSlow, schedSlow, m)) {
						if hasGenericMorePagesMark(m.Spec.GenericResponses) && isPagedBgLent(mockDb, m) {
							continue
						}
						bgUnfiltered = append(bgUnfiltered, m)
					} else {
						if !isGenericOpenTestOwnSessionMock(mockDb, svSlow, exactSlow, schedSlow, m) || !isGenericMockAlreadyConsumedInTest(mockDb, m) {
							ownUnfiltered = append(ownUnfiltered, m)
						}
					}
				}

				nowClock := integrations.AppClockNow(mockDb, time.Now())
				var filteredIdx, ownUnfIdx, bgIdx int
				var filteredUsedMask, ownUnfUsedMask, bgUsedMask bool
				if mockReplay {
					filteredIdx = findLiteralExactMatch(filteredMocks, reqBuff)
					ownUnfIdx = findLiteralExactMatch(ownUnfiltered, reqBuff)
					bgIdx = findLiteralExactMatch(bgUnfiltered, reqBuff)
				} else {
					filteredIdx, filteredUsedMask = findExactMatchOutcome(filteredMocks, reqBuff, true)
					ownUnfIdx, ownUnfUsedMask = findExactMatchOutcome(ownUnfiltered, reqBuff, true)
					bgIdx, bgUsedMask = findBgExactMatchFast(ctx, mockDb, bgUnfiltered, reqBuff)
				}
				if !mockReplay && filteredIdx != -1 && !filteredUsedMask && deferLiteralExactForClockShift(filteredMocks[filteredIdx], reqBuff, nowClock) {
					filteredIdx = -1
				}
				if !mockReplay && ownUnfIdx != -1 && !ownUnfUsedMask && deferLiteralExactForClockShift(ownUnfiltered[ownUnfIdx], reqBuff, nowClock) {
					ownUnfIdx = -1
				}
				if !mockReplay && bgIdx != -1 && !bgUsedMask && deferLiteralExactForClockShift(bgUnfiltered[bgIdx], reqBuff, nowClock) {
					bgIdx = -1
				}
				if filteredIdx != -1 && !filteredUsedMask && ownUnfIdx != -1 && !ownUnfUsedMask &&
					isGenericOpenTestOwnSessionMock(mockDb, svSlow, exactSlow, schedSlow, ownUnfiltered[ownUnfIdx]) &&
					!integrations.IsRecordingUsed(mockDb, ownUnfiltered[ownUnfIdx]) &&
					genericMockPlaceEarlier(ownUnfiltered[ownUnfIdx], filteredMocks[filteredIdx]) {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					matched := ownUnfiltered[ownUnfIdx]
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}
				if filteredIdx != -1 && !filteredUsedMask {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					matched := filteredMocks[filteredIdx]
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					logger.Debug("Filtered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}
				if ownUnfIdx != -1 && !ownUnfUsedMask {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					matched := ownUnfiltered[ownUnfIdx]
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}

				// Door (b): answered own recording that previously served the
				// SAME LIVE call bytes in this test (never outside a test, and
				// never matching recorded bytes of a mock taken by a look-alike).
				// First check for the next unused own recording whose recorded
				// request equals the one that answered last time; only when
				// none remains is the call a repeat (reads repeat lastOwn;
				// writes/deliveries check app-made/reordered unused own before
				// refusing).
				if filteredIdx == -1 && ownUnfIdx == -1 && !outside && !integrations.OutsideTestView(mockDb) {
					lastOwn, ok := findAnsweredOwnEqual(mockDb, reqBuff, reqKey)
					if !ok {
						if recOwn, okRec := lookupAnsweredOwnRecorded(mockDb, reqBuff, reqKey); okRec &&
							isGenericReadForRepeat(mockDb, recOwn, reqBuff, isReadReq) &&
							!deferLiteralExactForClockShift(recOwn, reqBuff, nowClock) {
							lastOwn, ok = recOwn, true
						}
					}
					if ok {
						if err := ctx.Err(); err != nil {
							return false, nil, err
						}
						var nextOwn *models.Mock
						for _, cand := range filteredMocks {
							if cand == nil {
								continue
							}
							if _, skip := refused[genericRefusedKey(cand)]; skip {
								continue
							}
							if sameRequests(cand.Spec.GenericRequests, lastOwn.Spec.GenericRequests) {
								nextOwn = cand
								break
							}
						}
						if nextOwn == nil {
							for _, cand := range ownUnfiltered {
								if cand == nil || isGenericMockAlreadyConsumedInTest(mockDb, cand) {
									continue
								}
								if _, skip := refused[genericRefusedKey(cand)]; skip {
									continue
								}
								if sameRequests(cand.Spec.GenericRequests, lastOwn.Spec.GenericRequests) {
									nextOwn = cand
									break
								}
							}
						}
						if nextOwn == nil && isReadReq() {
							if !dynBaseOptsReady {
								dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
								dynBaseOptsReady = true
							}
							if !dynBaseOpts.MockReplay && !integrations.MockReplaySession(mockDb) {
								ownUnused := make([]*models.Mock, 0, len(filteredMocks)+len(ownUnfiltered))
								ownUnused = append(ownUnused, filteredMocks...)
								ownUnused = append(ownUnused, ownUnfiltered...)
								nextOwn = findNextUnusedSameRecordedCall(lastOwn, ownUnused, func(m *models.Mock) bool {
									return isRefusedMock(refused, m)
								})
							}
						}
						if nextOwn != nil {
							if !genericFinalMayServe(mockDb, nextOwn, reqBuff, nil) {
								markRefused(&refused, nextOwn)
								continue
							}
							responseMock := make([]models.Payload, len(nextOwn.Spec.GenericResponses))
							copy(responseMock, nextOwn.Spec.GenericResponses)
							responseMock = rewriteAMQP091ResponseChannel(nextOwn.Spec.GenericRequests, reqBuff, responseMock)
							updatedMock := *nextOwn
							updatedMock.TestModeInfo.IsFiltered = false
							updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
							if !consumeOwnAndRecordLive(serving, mockDb, nextOwn, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
								markRefused(&refused, nextOwn)
								continue
							}
							stateServed(ctx, nextOwn, reqBuff)
							logger.Debug("Repeated live call advanced to next unused own recording", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
							return true, responseMock, nil
						}
						if isGenericReadForRepeat(mockDb, lastOwn, reqBuff, isReadReq) {
							opts := dynBaseOpts
							if !dynBaseOptsReady {
								opts = integrations.DynamicValOptions(mockDb, time.Time{})
							}
							if newerAns, okNewer := findNormalizedAnsweredOwnReadAfter(mockDb, reqBuff, opts, lastOwn); okNewer {
								lastOwn = newerAns
							}
							responseMock := make([]models.Payload, len(lastOwn.Spec.GenericResponses))
							copy(responseMock, lastOwn.Spec.GenericResponses)
							responseMock = rewriteAMQP091ResponseChannel(lastOwn.Spec.GenericRequests, reqBuff, responseMock)
							stateServed(ctx, lastOwn, reqBuff)
							logger.Debug("Repeated equal read answered from own last recording", zap.String("Mock", lastOwn.Name))
							return true, responseMock, nil
						}
						if mockReplay {
							return false, nil, nil
						}
						// Before refusing a repeated equal write or delivery,
						// look for an unused own recording differing ONLY by
						// app-made values or list/field reordering (never
						// UNCLEAR or Different); if found, serve the first in
						// recorded order with one notice.
						ownUnused := make([]*models.Mock, 0, len(filteredMocks)+len(ownUnfiltered))
						ownUnused = append(ownUnused, filteredMocks...)
						ownUnused = append(ownUnused, ownUnfiltered...)
						if len(ownUnused) > 0 {
							if !dynBaseOptsReady {
								dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
								dynBaseOptsReady = true
							}
							dynOut := findDynamicValMatchOutcomeInternal(ctx, ownUnused, reqBuff, mockDb, dynBaseOpts, logger, true, false)
							if dynOut.index != -1 && openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, ownUnused[dynOut.index]) {
								filteredOwnUnused := make([]*models.Mock, 0, len(ownUnused))
								for _, m := range ownUnused {
									if !openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, m) {
										filteredOwnUnused = append(filteredOwnUnused, m)
									}
								}
								ownUnused = filteredOwnUnused
								if len(ownUnused) > 0 {
									dynOut = findDynamicValMatchOutcomeInternal(ctx, ownUnused, reqBuff, mockDb, dynBaseOpts, logger, true, false)
								} else {
									dynOut = genericDynamicMatchOutcome{index: -1}
								}
							}
							if dynOut.index != -1 {
								matched := ownUnused[dynOut.index]
								if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
									markRefused(&refused, matched)
									continue
								}
								responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
								copy(responseMock, matched.Spec.GenericResponses)
								responseMock = rewriteAMQP091ResponseChannel(matched.Spec.GenericRequests, reqBuff, responseMock)
								updatedMock := *matched
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								if !consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
									markRefused(&refused, matched)
									continue
								}
								stateServed(ctx, matched, reqBuff)
								if len(dynOut.bindings) > 0 {
									recordGenericDynamicBindings(mockDb, dynOut)
								}
								noteGenericDynamicValServe(logger, mockDb, updatedMock.Name, dynOut)
								logger.Debug("Repeated equal write served from unused app-made/reordered own recording", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
								return true, responseMock, nil
							}
						}
						if lastOwn != nil && len(lastOwn.Spec.GenericResponses) > 0 && !models.IsMessageDelivery(lastOwn) && genericMockIsBareReceipt(lastOwn) {
							responseMock := make([]models.Payload, len(lastOwn.Spec.GenericResponses))
							copy(responseMock, lastOwn.Spec.GenericResponses)
							responseMock = rewriteAMQP091ResponseChannel(lastOwn.Spec.GenericRequests, reqBuff, responseMock)
							stateServed(ctx, lastOwn, reqBuff)
							logger.Debug("Repeated equal bare-receipt write confirmed from own last recording", zap.String("Mock", lastOwn.Name))
							return true, responseMock, nil
						}
						if !isAMQP091NoReplyLiveCall(reqBuff, mode.amqpConfirmed) && !isAMQP091PureHeartbeat(reqBuff) {
							return false, nil, nil
						}
					}
				}

				// Door (c): unused background or start-up recording that is EQUAL (literal).
				if bgIdx != -1 && !bgUsedMask {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					if isReadReq() {
						if pollChosen, pollDiff, pollClaimed := pickGenericExactBgReadFromSlice(mockDb, bgUnfiltered, bgIdx, reqBuff, refused, nowClock, mockReplay); pollChosen != nil && pollDiff {
							responseMock := make([]models.Payload, len(pollChosen.Spec.GenericResponses))
							copy(responseMock, pollChosen.Spec.GenericResponses)
							if pollClaimed {
								markGenericAnswerUsedOnStore(serving, mockDb, pollChosen)
								noteGenericBgServed(logger, mockDb, pollChosen)
							}
							stateServed(ctx, pollChosen, reqBuff)
							logger.Debug("Background poll read mock found for generic request", zap.String("Mock", pollChosen.Name))
							return true, responseMock, nil
						}
					}
					matched := bgUnfiltered[bgIdx]
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					noteGenericBgServed(logger, mockDb, matched)
					logger.Debug("Background mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}

				// Door (c2): equal start-up/background recording already
				// consumed earlier in the staging repeats its last answer
				// (latest first), never repeating message deliveries, single-use
				// per-test pool entries, paged responses, or AMQP no-reply publishes.
				if !outside && !integrations.OutsideTestView(mockDb) {
					if spentBg := integrations.SpentBackground(mockDb, models.GENERIC); len(spentBg) > 0 {
						revSpent := make([]*models.Mock, 0, len(spentBg))
						for i := len(spentBg) - 1; i >= 0; i-- {
							m := spentBg[i]
							if m == nil || models.IsMessageDelivery(m) || hasGenericMorePagesMark(m.Spec.GenericResponses) {
								continue
							}
							if m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimePerTest {
								continue
							}
							if isRefusedMock(refused, m) {
								continue
							}
							revSpent = append(revSpent, m)
						}
						if sIdx, sMask := findExactMatchOutcome(revSpent, reqBuff, true); sIdx != -1 && !sMask {
							matched := revSpent[sIdx]
							if mockReplay || !deferLiteralExactForClockShift(matched, reqBuff, nowClock) || (len(filteredMocks) == 0 && len(ownUnfiltered) == 0 && len(bgUnfiltered) == 0) {
								isNoReplyPub := false
								if raw, ok := recordedPayloadsBytes(matched.Spec.GenericRequests, maxGenericDynamicValBytes); ok {
									if _, _, allNoReply := extractAMQP091NoReplyUnits(raw, nil); allNoReply && isAMQPResponseHeartbeatOrEmpty(matched.Spec.GenericResponses) {
										isNoReplyPub = true
									}
								}
								if !isNoReplyPub {
									responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
									copy(responseMock, matched.Spec.GenericResponses)
									responseMock = rewriteAMQP091ResponseChannel(matched.Spec.GenericRequests, reqBuff, responseMock)
									stateServed(ctx, matched, reqBuff)
									noteGenericSpentBgRepeat(logger, mockDb, matched.Name)
									logger.Debug("Repeated equal start-up/background mock for generic request", zap.String("Mock", matched.Name))
									return true, responseMock, nil
								}
							}
						}
					}
				}

				if filteredIdx != -1 {
					if !dynBaseOptsReady {
						dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
						dynBaseOptsReady = true
					}
					if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, filteredMocks[filteredIdx]) ||
						(filteredUsedMask && !genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, nil, filteredMocks[filteredIdx], filteredMocks, dynBaseOpts)) {
						filteredIdx = -1
					}
				}
				if filteredIdx != -1 {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					matched := filteredMocks[filteredIdx]
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
						markRefused(&refused, matched)
						continue
					}
					if !consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					if filteredUsedMask {
						noteGenericMaskedServe(logger, mockDb, updatedMock.Name)
					}
					logger.Debug("Filtered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}
				if ownUnfIdx != -1 {
					if !dynBaseOptsReady {
						dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
						dynBaseOptsReady = true
					}
					if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, ownUnfiltered[ownUnfIdx]) ||
						(ownUnfUsedMask && !genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, nil, ownUnfiltered[ownUnfIdx], ownUnfiltered, dynBaseOpts)) {
						ownUnfIdx = -1
					}
				}
				if ownUnfIdx != -1 {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					matched := ownUnfiltered[ownUnfIdx]
					if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
						markRefused(&refused, matched)
						continue
					}
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					if ownUnfUsedMask {
						noteGenericMaskedServe(logger, mockDb, updatedMock.Name)
					}
					logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}
				if bgIdx != -1 && bgUsedMask {
					if !dynBaseOptsReady {
						dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
						dynBaseOptsReady = true
					}
					if !genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, nil, bgUnfiltered[bgIdx], bgUnfiltered, dynBaseOpts) {
						bgIdx = -1
					}
				}
				if bgIdx != -1 {
					matched := bgUnfiltered[bgIdx]
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
						markRefused(&refused, matched)
						continue
					}
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					noteGenericBgServed(logger, mockDb, matched)
					if bgUsedMask {
						noteGenericMaskedServe(logger, mockDb, updatedMock.Name)
					}
					logger.Debug("Background mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}
				if mockReplay {
					if isAMQP091PureHeartbeat(reqBuff) {
						return true, amqp091HeartbeatPayload(), nil
					}
					return false, nil, nil
				}
				if outside || integrations.OutsideTestView(mockDb) {
					if respDisk, okDisk := tryGenericOutsideExactDiskMock(ctx, logger, mockDb, reqBuff, newSentRequest(reqBuff), isReadReq()); okDisk {
						return true, respDisk, nil
					}
					if isGenericOutsideWriteRequest(mockDb, reqBuff) {
						poolCands := make([]*models.Mock, 0, len(filteredMocks)+len(unfilteredMocks))
						poolCands = append(poolCands, filteredMocks...)
						poolCands = append(poolCands, unfilteredMocks...)
						if len(poolCands) > 0 {
							if !dynBaseOptsReady {
								dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
								dynBaseOptsReady = true
							}
							var matched *models.Mock
							var exhausted, refusePause bool
							var outsideBindings []genericDynamicBinding
							var outsideScopeKey genericDynamicScopeKey
							var outsideHasScope bool
							if genericIsNonExactWindowClosed(mockDb) {
								var closedOwn []*models.Mock
								for _, m := range poolCands {
									if m == nil || isRefusedMock(refused, m) {
										continue
									}
									if isNonExactClosedWindowOwnCandidate(mockDb, m) {
										closedOwn = append(closedOwn, m)
									}
								}
								if len(closedOwn) > 0 {
									dynOut := findDynamicValMatchOutcomeWithOptsClosedOwn(ctx, closedOwn, reqBuff, mockDb, dynBaseOpts, logger)
									if dynOut.index != -1 {
										matched = closedOwn[dynOut.index]
										outsideBindings = dynOut.bindings
										outsideScopeKey = dynOut.scopeKey
										outsideHasScope = dynOut.hasScope
									}
								}
							}
							var sbeWriteClaim *genericShapeBucketStoreClaim
							if matched == nil {
								claimEcho, claimEp, _, _ := getGenericDynamicEcho(mockDb)
								claimEp = outsideWriteClaimEpoch(mockDb, claimEp)
								var writeCtx context.Context
								writeCtx, sbeWriteClaim = withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
									if ctx != nil && ctx.Err() != nil {
										return false
									}
									if !genericFinalMayServe(mockDb, cand, reqBuff, nil) {
										return false
									}
									if !tryClaimOutsideServedOnDB(mockDb, cand) {
										return false
									}
									if claimEcho != nil && !claimEcho.tryClaimOutsideWrite(claimEp, genericRefusedKey(cand)) {
										unclaimOutsideServedOnDB(mockDb, cand)
										return false
									}
									upd := *cand
									upd.TestModeInfo.IsFiltered = false
									upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
									if !consumeGenericMock(serving, mockDb, cand, &upd, true, false) {
										if claimEcho != nil {
											claimEcho.releaseOutsideWriteClaim(claimEp, genericRefusedKey(cand))
										}
										unclaimOutsideServedOnDB(mockDb, cand)
										return false
									}
									markOutsideServedOnDB(mockDb, cand)
									return true
								})
								matched, exhausted, refusePause, _, outsideBindings, outsideScopeKey, outsideHasScope = matchOutsideChangedWrite(writeCtx, logger, mockDb, reqBuff, poolCands, refused, nil, dynBaseOpts)
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								if sbeWriteClaim != nil && sbeWriteClaim.claimed != nil && sbeWriteClaim.claimed == matched {
									exhausted = true
								}
							}
							if refusePause {
								return false, nil, nil
							}
							if matched != nil {
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
									markRefused(&refused, matched)
									continue
								}
								claimEcho, claimEp, _, _ := getGenericDynamicEcho(mockDb)
								claimEp = outsideWriteClaimEpoch(mockDb, claimEp)
								if !exhausted {
									if !tryClaimOutsideServedOnDB(mockDb, matched) {
										markRefused(&refused, matched)
										continue
									}
									if claimEcho != nil && !claimEcho.tryClaimOutsideWrite(claimEp, genericRefusedKey(matched)) {
										unclaimOutsideServedOnDB(mockDb, matched)
										markRefused(&refused, matched)
										continue
									}
								}
								responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
								copy(responseMock, matched.Spec.GenericResponses)
								updatedMock := *matched
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if !exhausted {
									if !consumeGenericMock(serving, mockDb, matched, &updatedMock, true, false) {
										if claimEcho != nil {
											claimEcho.releaseOutsideWriteClaim(claimEp, genericRefusedKey(matched))
										}
										unclaimOutsideServedOnDB(mockDb, matched)
										markRefused(&refused, matched)
										continue
									}
									markOutsideServedOnDB(mockDb, matched)
								}
								stateServed(ctx, matched, reqBuff)
								if claimEcho != nil && outsideHasScope && len(outsideBindings) > 0 {
									claimEcho.recordBindings(claimEp, outsideScopeKey, outsideBindings)
								}
								noteGenericBgServed(logger, mockDb, matched)
								noteGenericOutsideWriteServe(logger, mockDb, genericOutsideWriteShape(reqBuff), updatedMock.Name)
								return true, responseMock, nil
							}
						}
						if outside && !mockReplayOutside {
							if !dynBaseOptsReady {
								dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
							}
							if respA, okA := outsideRuleASecondLook(ctx, logger, mockDb, reqBuff, filteredMocks, unfilteredMocks, dynBaseOpts, false); okA {
								return true, respA, nil
							}
						}
						return false, nil, nil
					}
					if len(bgUnfiltered) > 0 && poolHasClockShiftedDate(bgUnfiltered, reqBuff, nowClock) {
						if !dynBaseOptsReady {
							dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
							dynBaseOptsReady = true
						}
						bgUsedFn := func(m *models.Mock) bool {
							return isOutsideServedOnDB(mockDb, m) || wasBgMockServed(mockDb, m)
						}
						bgCands, _ := narrowGenericCandidatesByBodyKey(ctx, logger, mockDb, "open_bg_clk", bgUnfiltered, reqBuff, !isReadReq(), bgUsedFn)
						bgDyn := findDynamicValMatchOutcomeWithOptsServed(ctx, bgCands, reqBuff, mockDb, dynBaseOpts, logger, true, bgUsedFn)
						if bgDyn.index != -1 {
							matched := bgCands[bgDyn.index]
							if err := ctx.Err(); err != nil {
								return false, nil, err
							}
							if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
								markRefused(&refused, matched)
								continue
							}
							responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
							copy(responseMock, matched.Spec.GenericResponses)
							updatedMock := *matched
							updatedMock.TestModeInfo.IsFiltered = false
							updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
							if !consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false) {
								markRefused(&refused, matched)
								continue
							}
							markOutsideServedOnDB(mockDb, matched)
							stateServed(ctx, matched, reqBuff)
							noteGenericBgServed(logger, mockDb, matched)
							return true, responseMock, nil
						}
					}
					if outside && !mockReplayOutside {
						if !dynBaseOptsReady {
							dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
						}
						if respA, okA := outsideRuleASecondLook(ctx, logger, mockDb, reqBuff, filteredMocks, unfilteredMocks, dynBaseOpts, isReadReq()); okA {
							return true, respA, nil
						}
					}
					return false, nil, nil
				}
				if !dynBaseOptsReady {
					dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
					dynBaseOptsReady = true
				}
				ownExact := make([]*models.Mock, 0, len(filteredMocks)+len(ownUnfiltered))
				ownExact = append(ownExact, filteredMocks...)
				ownExact = append(ownExact, ownUnfiltered...)
				// Normalized-equal read doors BEFORE Door (d) &
				// ColdCacheReadPool, preserving strict door order:
				// (a) unused own -> (b) answered own (checking next unused
				// same recorded call first) ->
				// (c) unused background -> (c2) spent background.
				if isReadReq() {
					if ownNorm, okOwn := findNormalizedReadMatch(ownExact, reqBuff, dynBaseOpts, nil); okOwn {
						if !genericFinalMayServe(mockDb, ownNorm, reqBuff, nil) {
							markRefused(&refused, ownNorm)
							continue
						}
						responseMock := make([]models.Payload, len(ownNorm.Spec.GenericResponses))
						copy(responseMock, ownNorm.Spec.GenericResponses)
						responseMock = rewriteAMQP091ResponseChannel(ownNorm.Spec.GenericRequests, reqBuff, responseMock)
						updatedMock := *ownNorm
						updatedMock.TestModeInfo.IsFiltered = false
						updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
						if err := ctx.Err(); err != nil {
							return false, nil, err
						}
						if !consumeOwnAndRecordLive(serving, mockDb, ownNorm, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
							markRefused(&refused, ownNorm)
							continue
						}
						stateServed(ctx, ownNorm, reqBuff)
						noteClickHouseNormalizedServe(logger, mockDb, updatedMock.Name, ownNorm.Spec.GenericRequests, reqBuff)
						return true, responseMock, nil
					}
					if ansOwn, okAns := findNormalizedAnsweredOwnRead(mockDb, reqBuff, dynBaseOpts); okAns {
						if nextOwn := findNextUnusedSameRecordedCall(ansOwn, ownExact, nil); nextOwn != nil {
							if !genericFinalMayServe(mockDb, nextOwn, reqBuff, nil) {
								markRefused(&refused, nextOwn)
								continue
							}
							responseMock := make([]models.Payload, len(nextOwn.Spec.GenericResponses))
							copy(responseMock, nextOwn.Spec.GenericResponses)
							responseMock = rewriteAMQP091ResponseChannel(nextOwn.Spec.GenericRequests, reqBuff, responseMock)
							updatedMock := *nextOwn
							updatedMock.TestModeInfo.IsFiltered = false
							updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
							if err := ctx.Err(); err != nil {
								return false, nil, err
							}
							if !consumeOwnAndRecordLive(serving, mockDb, nextOwn, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
								markRefused(&refused, nextOwn)
								continue
							}
							stateServed(ctx, nextOwn, reqBuff)
							return true, responseMock, nil
						}
						responseMock := make([]models.Payload, len(ansOwn.Spec.GenericResponses))
						copy(responseMock, ansOwn.Spec.GenericResponses)
						responseMock = rewriteAMQP091ResponseChannel(ansOwn.Spec.GenericRequests, reqBuff, responseMock)
						stateServed(ctx, ansOwn, reqBuff)
						noteClickHouseNormalizedServe(logger, mockDb, ansOwn.Name, ansOwn.Spec.GenericRequests, reqBuff)
						return true, responseMock, nil
					}
					if bgNorm, bgNormDiff, bgNormClaimed := findNormalizedBgReadPollWithDB(ctx, mockDb, bgUnfiltered, reqBuff, dynBaseOpts, refused, nil, true); bgNorm != nil {
						if !genericFinalMayServe(mockDb, bgNorm, reqBuff, nil) {
							markRefused(&refused, bgNorm)
							continue
						}
						responseMock := make([]models.Payload, len(bgNorm.Spec.GenericResponses))
						copy(responseMock, bgNorm.Spec.GenericResponses)
						responseMock = rewriteAMQP091ResponseChannel(bgNorm.Spec.GenericRequests, reqBuff, responseMock)
						if err := ctx.Err(); err != nil {
							return false, nil, err
						}
						if bgNormDiff {
							if bgNormClaimed {
								markGenericAnswerUsedOnStore(serving, mockDb, bgNorm)
								noteGenericBgServed(logger, mockDb, bgNorm)
							}
							stateServed(ctx, bgNorm, reqBuff)
							noteClickHouseNormalizedServe(logger, mockDb, bgNorm.Name, bgNorm.Spec.GenericRequests, reqBuff)
							return true, responseMock, nil
						}
						updatedMock := *bgNorm
						updatedMock.TestModeInfo.IsFiltered = false
						updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
						repeatableBgNorm := isGenericRepeatableBgRead(bgNorm, isReadReq(), genericOutsideMockBelongsToNoTest(mockDb, bgNorm))
						var bgNormReadKey genericBgReadReqServedKey
						if repeatableBgNorm {
							bgNormReadKey = genericBgNormalizedReadKey(reqBuff, reqKey)
						}
						var consumedBgNorm bool
						if !repeatableBgNorm || !wasBgMockOrReadKeyServed(mockDb, bgNorm, bgNormReadKey) {
							consumedBgNorm = consumeGenericMock(serving, mockDb, bgNorm, &updatedMock, useOutsidePool, false)
						}
						if !consumedBgNorm && !repeatableBgNorm {
							markRefused(&refused, bgNorm)
							continue
						}
						stateServed(ctx, bgNorm, reqBuff)
						noteClickHouseNormalizedServe(logger, mockDb, updatedMock.Name, bgNorm.Spec.GenericRequests, reqBuff)
						if consumedBgNorm {
							noteGenericBgServed(logger, mockDb, bgNorm)
							if repeatableBgNorm {
								noteBgReadKeyServed(mockDb, bgNormReadKey)
							}
						}
						return true, responseMock, nil
					}
					if exactBg, okBg := findExactSpentBackgroundRead(mockDb, reqBuff, dynBaseOpts, refused); okBg && (!deferLiteralExactForClockShift(exactBg, reqBuff, nowClock) || (len(ownExact) == 0 && len(bgUnfiltered) == 0)) {
						responseMock := make([]models.Payload, len(exactBg.Spec.GenericResponses))
						copy(responseMock, exactBg.Spec.GenericResponses)
						responseMock = rewriteAMQP091ResponseChannel(exactBg.Spec.GenericRequests, reqBuff, responseMock)
						stateServed(ctx, exactBg, reqBuff)
						noteGenericSpentBgRepeat(logger, mockDb, exactBg.Name)
						return true, responseMock, nil
					}
				}
				// Door (d): app-made or unclear look-alikes.
				// Order:
				// 1. unused own recordings
				// 2. unused background/start-up recordings
				// 3. AMQP no-confirm publish / ack sub-unit match or exhausted keep-open
				// 4. glued multi-unit AMQP / LDAP messages
				// 5. spent background/start-up recordings (latest first, 1 notice)
				// 6. last-door fallback: released selection checked by closed-list judge

				var matched *models.Mock
				var dynOut genericDynamicMatchOutcome
				inBg := false
				bgPausedRefuse := false

				nonExactWrite := genericIsNonExactRealStore(mockDb) && isGenericOutsideWriteRequest(mockDb, reqBuff)
				nonExactClosedWrite := nonExactWrite && genericIsNonExactWindowClosed(mockDb)
				ownTestWrites := ownExact
				var nonExactOutsideBg []*models.Mock
				if nonExactWrite && len(ownExact) > 0 {
					ownTestWrites, nonExactOutsideBg = splitNonExactOutsideWrites(mockDb, ownExact)
				}
				if nonExactClosedWrite && len(ownTestWrites) > 0 {
					filteredOwn := make([]*models.Mock, 0, len(ownTestWrites))
					for _, m := range ownTestWrites {
						if isNonExactClosedWindowOwnCandidate(mockDb, m) {
							filteredOwn = append(filteredOwn, m)
						}
					}
					ownTestWrites = filteredOwn
				}
				runSlowOwnWriteDyn := func() {
					if len(ownTestWrites) == 0 {
						return
					}
					dynOut = findDynamicValMatchOutcomeWithOpts(ctx, ownTestWrites, reqBuff, mockDb, dynBaseOpts, logger)
					if dynOut.index != -1 {
						cand := ownTestWrites[dynOut.index]
						if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, cand) {
							allowedOwn := make([]*models.Mock, 0, len(ownTestWrites))
							for _, m := range ownTestWrites {
								if !openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, m) {
									allowedOwn = append(allowedOwn, m)
								}
							}
							if len(allowedOwn) > 0 {
								dynOut = findDynamicValMatchOutcomeWithOpts(ctx, allowedOwn, reqBuff, mockDb, dynBaseOpts, logger)
								if dynOut.index != -1 {
									matched = allowedOwn[dynOut.index]
								}
							} else {
								dynOut = genericDynamicMatchOutcome{index: -1}
							}
						} else {
							matched = cand
						}
					}
				}
				runSlowOwnWriteDyn()
				if matched == nil && (nonExactClosedWrite || len(nonExactOutsideBg) > 0 || len(bgUnfiltered) > 0 || isGenericOutsideWriteRequest(mockDb, reqBuff)) {
					if isGenericOutsideWriteRequest(mockDb, reqBuff) {
						bgPool := bgUnfiltered
						if len(nonExactOutsideBg) > 0 {
							bgPool = make([]*models.Mock, 0, len(nonExactOutsideBg)+len(bgUnfiltered))
							bgPool = append(bgPool, nonExactOutsideBg...)
							bgPool = append(bgPool, bgUnfiltered...)
						}
						if len(bgPool) > 0 || len(integrations.SpentBackground(mockDb, models.GENERIC)) > 0 {
							bgMatched, bgExhausted, bgRefusePause, _, bgBindings, bgScope, bgHasScope := matchOutsideChangedWritePool(ctx, logger, mockDb, reqBuff, bgPool, true, "open_slow", formatNonExactExtraTag(len(nonExactOutsideBg)), refused, nil, dynBaseOpts)
							if err := ctx.Err(); err != nil {
								return false, nil, err
							}
							if bgRefusePause {
								if !isGenericNoReplyPublish(reqBuff, mode.amqpConfirmed) {
									bgPausedRefuse = true
								}
							} else if bgMatched != nil {
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								if !genericFinalMayServe(mockDb, bgMatched, reqBuff, nil) {
									markRefused(&refused, bgMatched)
									continue
								}
								if !bgExhausted && len(reqBuff) > 0 && len(reqBuff[0]) >= 8 && (reqBuff[0][0] == 0x01 || reqBuff[0][0] == 0x03) && genericMockInFuturePause(mockDb, bgMatched) {
									bgExhausted = true
								}
								var claimEcho *genericDynamicEchoState
								var claimEp uint64
								if !bgExhausted {
									claimEcho, claimEp, _, _ = getGenericDynamicEcho(mockDb)
									claimEp = outsideWriteClaimEpoch(mockDb, claimEp)
									if !tryClaimOutsideServedOnDB(mockDb, bgMatched) {
										markRefused(&refused, bgMatched)
										continue
									}
									if claimEcho != nil && !claimEcho.tryClaimOutsideWrite(claimEp, genericRefusedKey(bgMatched)) {
										unclaimOutsideServedOnDB(mockDb, bgMatched)
										markRefused(&refused, bgMatched)
										continue
									}
								}
								responseMock := make([]models.Payload, len(bgMatched.Spec.GenericResponses))
								copy(responseMock, bgMatched.Spec.GenericResponses)
								responseMock = rewriteAMQP091ResponseChannel(bgMatched.Spec.GenericRequests, reqBuff, responseMock)
								updatedMock := *bgMatched
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if !bgExhausted {
									if !consumeGenericMock(serving, mockDb, bgMatched, &updatedMock, useOutsidePool, false) {
										if claimEcho != nil {
											claimEcho.releaseOutsideWriteClaim(claimEp, genericRefusedKey(bgMatched))
										}
										unclaimOutsideServedOnDB(mockDb, bgMatched)
										markRefused(&refused, bgMatched)
										continue
									}
									markOutsideServedOnDB(mockDb, bgMatched)
									noteGenericBgServed(logger, mockDb, bgMatched)
									if claimEcho != nil && bgHasScope && len(bgBindings) > 0 {
										claimEcho.recordBindings(claimEp, bgScope, bgBindings)
									}
								}
								stateServed(ctx, bgMatched, reqBuff)
								noteGenericOutsideWriteServe(logger, mockDb, genericOutsideWriteShape(reqBuff), updatedMock.Name)
								return true, responseMock, nil
							}
						}
					} else if len(bgUnfiltered) > 0 {
						if isReadReq() && !outside && !integrations.OutsideTestView(mockDb) && !mockReplay && isTDSReadPacketBuf(reqBuff) {
							if respOwn, okOwn := tryRepeatAnsweredOwnReadBeforeBg(ctx, logger, serving, mockDb, reqBuff, dynBaseOpts, &openOwnGuard, bgUnfiltered); okOwn {
								return true, respOwn, nil
							}
						}
						openReadRefused := false
						if isReadReq() && !outside && !integrations.OutsideTestView(mockDb) && !mockReplay && !genericShapeBucketRAMTooSmall(mockDb, len(bgUnfiltered)) {
							if total := totalBytes(reqBuff); total > 0 && total <= maxGenericDynamicValBytes {
								liveRaw := joinChunksBounded(reqBuff, total)
								presentOnly := isTDSReadPacketBuf(reqBuff) && hasOpenTestPresentPauseSchedule(mockDb)
								if sbeHandled, sbeResp, sbeChosen, sbeShape := tryGenericShapeBucketOpenRead(ctx, mockDb, reqBuff, liveRaw, bgUnfiltered, ownUnfiltered, refused, dynBaseOpts, presentOnly); sbeHandled {
									if sbeChosen != nil {
										finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, sbeChosen, sbeShape, false)
										return true, sbeResp, nil
									}
									return false, nil, nil
								}
							}
						}
						if !openReadRefused {
							bgFastRefused := false
							if genericExactMatching(mockDb) && isReadReq() && !outside && !integrations.OutsideTestView(mockDb) && !mockReplay && isTDSReadPacketBuf(reqBuff) && hasOpenTestPresentPauseSchedule(mockDb) {
								if respRead, chosenRead, shapeKeyRead, shouldConsumeRead, markSecondLookRead, okRead := matchOpenTestOutsideChangedReadWithRefuse(ctx, logger, mockDb, reqBuff, bgUnfiltered, ownUnfiltered, refused, dynBaseOpts, true, &bgFastRefused); okRead {
									if !genericFinalMayServe(mockDb, chosenRead, reqBuff, nil) {
										markRefused(&refused, chosenRead)
										continue
									}
									if shouldConsumeRead {
										if err := ctx.Err(); err != nil {
											return false, nil, err
										}
										repeatableBgRead := isGenericRepeatableBgRead(chosenRead, true, false)
										if !tryClaimOutsideServedOnDB(mockDb, chosenRead) {
											if repeatableBgRead {
												if repeatableBgReadRetries < maxRepeatableBgReadClaimRetries {
													repeatableBgReadRetries++
													continue
												}
												finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, chosenRead, shapeKeyRead, markSecondLookRead)
												return true, respRead, nil
											}
											markRefused(&refused, chosenRead)
											continue
										} else {
											updatedRead := *chosenRead
											updatedRead.TestModeInfo.IsFiltered = false
											updatedRead.TestModeInfo.SortOrder = pkg.GetNextSortNum()
											if !consumeGenericMock(serving, mockDb, chosenRead, &updatedRead, useOutsidePool, false) {
												unclaimOutsideServedOnDB(mockDb, chosenRead)
												if !repeatableBgRead {
													markRefused(&refused, chosenRead)
													continue
												}
											} else {
												noteGenericBgServed(logger, mockDb, chosenRead)
											}
										}
									}
									finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, chosenRead, shapeKeyRead, markSecondLookRead)
									return true, respRead, nil
								}
							}
							if !bgFastRefused {
								bgUsedFn := func(m *models.Mock) bool {
									return wasBgMockServed(mockDb, m) || integrations.IsOutsidePoolUsed(mockDb, m.Name) || isOutsideServedOnDB(mockDb, m)
								}
								bgCands, _ := narrowGenericCandidatesByBodyKey(ctx, logger, mockDb, "open_bg_dyn", bgUnfiltered, reqBuff, !isReadReq(), bgUsedFn)
								dynOut = findDynamicValMatchOutcomeWithOptsServed(ctx, bgCands, reqBuff, mockDb, dynBaseOpts, logger, false, bgUsedFn)
								if dynOut.index != -1 {
									matched = bgCands[dynOut.index]
									inBg = true
								}
							}
						}
					}
				}
				if matched == nil && bgPausedRefuse && (nonExactClosedWrite || len(ownTestWrites) == 0 || canReturnEarlyOnBgSnapRefuse(mockDb, reqBuff, ownTestWrites, nil, isReadReq())) {
					return false, nil, nil
				}
				// For known reads (including prepared SELECT EXECUTE), prefer
				// an already-answered own read (checking next unused same
				// recorded call first so NEW -> PAID -> PAID answers in order)
				// or a cross-test ColdCacheReadPool exact match BEFORE serving
				// a look-alike recording of another key (except when own unused
				// recording differs only by a same-clock-distance calendar date).
				if isReadReq() {
					if matched == nil || (dynOut.unclear && !dynOut.softDateUnclear && !dynOut.softBoltBookmarks && !dynOut.softCHClientMeta) {
						allowHandshakeUnclear := matched == nil && isGenericOutsideHandshakeOrLoginBuf(reqBuff)
						if dynRead, readOut, okRead := findAnsweredOwnDynamicRead(ctx, mockDb, reqBuff, dynBaseOpts, logger, allowHandshakeUnclear); okRead && !openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, dynRead) {
							if nextOwn := findNextUnusedSameRecordedCall(dynRead, ownExact, nil); nextOwn != nil {
								if !genericFinalMayServe(mockDb, nextOwn, reqBuff, nil) {
									markRefused(&refused, nextOwn)
									continue
								}
								responseMock := make([]models.Payload, len(nextOwn.Spec.GenericResponses))
								copy(responseMock, nextOwn.Spec.GenericResponses)
								responseMock = rewriteAMQP091ResponseChannel(nextOwn.Spec.GenericRequests, reqBuff, responseMock)
								updatedMock := *nextOwn
								updatedMock.TestModeInfo.IsFiltered = false
								updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if err := ctx.Err(); err != nil {
									return false, nil, err
								}
								if !consumeOwnAndRecordLive(serving, mockDb, nextOwn, &updatedMock, useOutsidePool, outside, reqBuff, reqKey) {
									markRefused(&refused, nextOwn)
									continue
								}
								stateServed(ctx, nextOwn, reqBuff)
								if len(readOut.bindings) > 0 {
									recordGenericDynamicBindings(mockDb, readOut)
								}
								noteGenericDynamicValServe(logger, mockDb, updatedMock.Name, readOut)
								return true, responseMock, nil
							}
							if genericFinalMayServe(mockDb, dynRead, reqBuff, nil) {
								responseMock := make([]models.Payload, len(dynRead.Spec.GenericResponses))
								copy(responseMock, dynRead.Spec.GenericResponses)
								responseMock = rewriteAMQP091ResponseChannel(dynRead.Spec.GenericRequests, reqBuff, responseMock)
								stateServed(ctx, dynRead, reqBuff)
								if len(readOut.bindings) > 0 {
									recordGenericDynamicBindings(mockDb, readOut)
								}
								noteGenericDynamicValServe(logger, mockDb, dynRead.Name, readOut)
								return true, responseMock, nil
							}
						}
					}
					if matched != nil && !outside && !integrations.OutsideTestView(mockDb) &&
						!dynOut.exactLiteral &&
						(inBg || (!dynOut.hasSameDistDate && !isOwnSameClockDistanceDateFit(matched, reqBuff, dynBaseOpts))) {
						if okCold, coldResp := tryMatchColdCacheRead(ctx, logger, reqBuff, mockDb, dynBaseOpts); okCold {
							return true, coldResp, nil
						}
					}
				}
				if matched != nil {
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					responseMock = rewriteAMQP091ResponseChannel(matched.Spec.GenericRequests, reqBuff, responseMock)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
						markRefused(&refused, matched)
						continue
					}
					var consumedOK bool
					repeatableBgRead := inBg && isGenericRepeatableBgRead(matched, isReadReq(), false)
					if inBg {
						if !repeatableBgRead || !wasBgMockServed(mockDb, matched) {
							consumedOK = consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false)
						}
					} else {
						consumedOK = consumeOwnAndRecordLive(serving, mockDb, matched, &updatedMock, useOutsidePool, outside, reqBuff, reqKey)
					}
					if !consumedOK && !repeatableBgRead {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					if inBg && consumedOK {
						noteGenericBgServed(logger, mockDb, matched)
					}
					if len(dynOut.bindings) > 0 {
						recordGenericDynamicBindings(mockDb, dynOut)
					}
					noteGenericDynamicValServe(logger, mockDb, updatedMock.Name, dynOut)
					logger.Debug("Dynamic-value mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}

				// Coalesced multi-unit AMQP requests (e.g. two confirmed
				// publishes or mixed answered + no-confirm publishes sent
				// within the quiet window) and coalesced LDAP BER messages:
				// checked BEFORE unconfirmed no-reply exhaustion so glued
				// confirmed publishes match their recorded acks in order.
				bgDoorUnfiltered := bgUnfiltered
				if bgPausedRefuse {
					bgDoorUnfiltered = nil
				}
				if okGlued, gluedResp := tryMatchGluedAMQP091Units(
					ctx, logger, reqBuff, serving, mockDb,
					ownExact, bgDoorUnfiltered, dynBaseOpts, mode.amqpConfirmed,
					useOutsidePool, outside,
				); okGlued {
					return true, gluedResp, nil
				}
				if okLDAP, ldapResp := tryMatchGluedLDAPMessages(
					ctx, logger, reqBuff, serving, mockDb,
					ownExact, bgDoorUnfiltered, dynBaseOpts,
					useOutsidePool, outside,
				); okLDAP {
					return true, ldapResp, nil
				}
				// Reverse of gluing: when the recorder coalesced multiple AMQP
				// or LDAP units before one server answer and live replay sends
				// them separately, claim each recorded unit in order.
				if okMultiAMQP, multiResp := tryMatchAMQP091MultiUnitRecording(
					ctx, logger, reqBuff, serving, mockDb,
					ownExact, bgDoorUnfiltered, dynBaseOpts,
					useOutsidePool, outside,
				); okMultiAMQP {
					return true, multiResp, nil
				}
				if okMultiLDAP, multiLDAPResp := tryMatchLDAPMultiUnitRecording(
					ctx, logger, reqBuff, serving, mockDb,
					ownExact, bgDoorUnfiltered, dynBaseOpts,
					useOutsidePool, outside,
				); okMultiLDAP {
					return true, multiLDAPResp, nil
				}

				// RabbitMQ publish without confirms (and basic.ack/nack/reject):
				// match unconsumed parts of recorded [P1,hb], [hb,P1], or
				// [P1,P2,P3] (each recorded publish once); when no matching own
				// route remains, emit one notice and keep the connection open.
				amqpOutcome, amqpResp, _ := tryMatchAMQP091NoReply(
					ctx, logger, reqBuff, reqKey, serving, mockDb,
					ownExact, bgDoorUnfiltered, dynBaseOpts, mode.amqpConfirmed,
					useOutsidePool, outside,
				)
				switch amqpOutcome {
				case amqpNoReplyMatched, amqpNoReplyExhausted:
					return true, amqpResp, nil
				case amqpNoReplyRefused:
					return false, nil, nil
				}

				// Joined MQTT PUBLISH ([P1,P2,...,PINGREQ] -> PINGRESP or
				// [P1,P2] -> [A1,A2]) and joined STOMP SEND ([S1,S2]) writes:
				// match each live publish against an unclaimed recorded unit
				// strictly via the closed-list publish judge.
				brokerOutcome, brokerResp := tryMatchMQTTOrSTOMPJoinedPublish(
					ctx, logger, reqBuff, reqKey, serving, mockDb,
					ownExact, bgDoorUnfiltered, dynBaseOpts,
					useOutsidePool, outside,
				)
				switch brokerOutcome {
				case amqpNoReplyMatched, amqpNoReplyExhausted:
					return true, brokerResp, nil
				case amqpNoReplyRefused:
					return false, nil, nil
				}

				// When unused own and unused background are exhausted, repeat
				// the last fitting spent background recording (latest first,
				// never message deliveries or AMQP no-reply publishes) with one
				// notice per test set.
				if !bgPausedRefuse {
					spentBg := integrations.SpentBackground(mockDb, models.GENERIC)
					if len(spentBg) > 0 || len(bgClaimLost) > 0 {
						revSpent := make([]*models.Mock, 0, len(spentBg)+len(bgClaimLost))
						var seenSpent map[*models.Mock]struct{}
						if len(bgClaimLost) > 0 {
							seenSpent = make(map[*models.Mock]struct{}, len(spentBg)+len(bgClaimLost))
						}
						appendSpent := func(m *models.Mock) {
							if m == nil || models.IsMessageDelivery(m) || hasGenericMorePagesMark(m.Spec.GenericResponses) {
								return
							}
							if m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimePerTest && !isReadReq() {
								return
							}
							if isRefusedMock(refused, m) {
								return
							}
							if seenSpent != nil {
								if _, dup := seenSpent[m]; dup {
									return
								}
								seenSpent[m] = struct{}{}
							}
							if raw, ok := recordedPayloadsBytes(m.Spec.GenericRequests, maxGenericDynamicValBytes); ok {
								if _, _, allNoReply := extractAMQP091NoReplyUnits(raw, nil); allNoReply && isAMQPResponseHeartbeatOrEmpty(m.Spec.GenericResponses) {
									return
								}
							}
							revSpent = append(revSpent, m)
						}
						for i := len(spentBg) - 1; i >= 0; i-- {
							appendSpent(spentBg[i])
						}
						for i := len(bgClaimLost) - 1; i >= 0; i-- {
							appendSpent(bgClaimLost[i])
						}
						if len(revSpent) > 0 {
							spentOut := findDynamicValMatchOutcomeWithOpts(ctx, revSpent, reqBuff, mockDb, dynBaseOpts, logger)
							if spentOut.index != -1 {
								sMatched := revSpent[spentOut.index]
								if genericFinalMayServe(mockDb, sMatched, reqBuff, nil) {
									responseMock := make([]models.Payload, len(sMatched.Spec.GenericResponses))
									copy(responseMock, sMatched.Spec.GenericResponses)
									responseMock = rewriteAMQP091ResponseChannel(sMatched.Spec.GenericRequests, reqBuff, responseMock)
									stateServed(ctx, sMatched, reqBuff)
									if len(spentOut.bindings) > 0 {
										recordGenericDynamicBindings(mockDb, spentOut)
									}
									noteGenericSpentBgRepeat(logger, mockDb, sMatched.Name)
									logger.Debug("Repeated spent background look-alike mock for generic request", zap.String("Mock", sMatched.Name))
									return true, responseMock, nil
								}
							}
						}
					}
				}

				// Recognized reads / handshakes / prepared SELECTs whose only
				// differences from an already-answered own recording are
				// app-made (e.g. Cassandra Java 4 client timestamps): repeat
				// the own recording's answer instead of refusing.
				if isReadReq() {
					if dynRead, readOut, okRead := findAnsweredOwnDynamicRead(ctx, mockDb, reqBuff, dynBaseOpts, logger, isGenericOutsideHandshakeOrLoginBuf(reqBuff)); okRead && !openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, dynRead) {
						if genericFinalMayServe(mockDb, dynRead, reqBuff, nil) {
							responseMock := make([]models.Payload, len(dynRead.Spec.GenericResponses))
							copy(responseMock, dynRead.Spec.GenericResponses)
							responseMock = rewriteAMQP091ResponseChannel(dynRead.Spec.GenericRequests, reqBuff, responseMock)
							stateServed(ctx, dynRead, reqBuff)
							if len(readOut.bindings) > 0 {
								recordGenericDynamicBindings(mockDb, readOut)
							}
							noteGenericDynamicValServe(logger, mockDb, dynRead.Name, readOut)
							logger.Debug("Repeated dynamic read answered from own last recording", zap.String("Mock", dynRead.Name))
							return true, responseMock, nil
						}
					}
					// Cold-cache READ/handshake fallback across tests: only
					// consulted on known reads/handshakes (never writes), never
					// consumes or retains the candidate, refuses cross-user/auth
					// differences, and records the origin notice.
					if !outside && !integrations.OutsideTestView(mockDb) {
						if okCold, coldResp := tryMatchColdCacheRead(ctx, logger, reqBuff, mockDb, dynBaseOpts); okCold {
							return true, coldResp, nil
						}
						if !mockReplay && genericExactMatching(mockDb) && isTDSReadPacketBuf(reqBuff) {
							if respRead, chosenRead, shapeKeyRead, shouldConsumeRead, markSecondLookRead, okRead := matchOpenTestOutsideChangedRead(ctx, logger, mockDb, reqBuff, bgUnfiltered, ownUnfiltered, refused, dynBaseOpts, false); okRead {
								if !genericFinalMayServe(mockDb, chosenRead, reqBuff, nil) {
									markRefused(&refused, chosenRead)
									continue
								}
								if shouldConsumeRead {
									if err := ctx.Err(); err != nil {
										return false, nil, err
									}
									repeatableBgRead := isGenericRepeatableBgRead(chosenRead, true, false)
									if !tryClaimOutsideServedOnDB(mockDb, chosenRead) {
										if repeatableBgRead {
											if repeatableBgReadRetries < maxRepeatableBgReadClaimRetries {
												repeatableBgReadRetries++
												continue
											}
										} else {
											markRefused(&refused, chosenRead)
											continue
										}
									} else {
										updatedRead := *chosenRead
										updatedRead.TestModeInfo.IsFiltered = false
										updatedRead.TestModeInfo.SortOrder = pkg.GetNextSortNum()
										if !consumeGenericMock(serving, mockDb, chosenRead, &updatedRead, useOutsidePool, false) {
											unclaimOutsideServedOnDB(mockDb, chosenRead)
											if !repeatableBgRead {
												markRefused(&refused, chosenRead)
												continue
											}
										} else {
											noteGenericBgServed(logger, mockDb, chosenRead)
										}
									}
								}
								finalizeOpenTestOutsideReadServe(ctx, logger, mockDb, reqBuff, chosenRead, shapeKeyRead, markSecondLookRead)
								return true, respRead, nil
							}
						}
					}
				}

				// Last-door fallback: before refusing an in-test call, ask
				// which recording released selection would pick out of unused
				// own + unused background (never a used write, never another
				// test's), and run it through the closed-list judge. Refuse
				// only on a closed-list reason; otherwise serve with one notice.
				var lastDoorCand *models.Mock
				lastDoorInBg := false
				var liveRawLD []byte
				if total := totalBytes(reqBuff); total > 0 && total <= maxGenericDynamicValBytes {
					liveRawLD = joinChunksBounded(reqBuff, total)
				}
				lastDoorHandshake := isGenericOutsideHandshakeOrLogin(liveRawLD)
				var ldRule5 *integrations.LearnedMarkRule5Lookup
				lastDoorAllowed := func(cand *models.Mock) bool {
					if cand == nil {
						return false
					}
					if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, dynBaseOpts, bgUnfiltered, cand) {
						return false
					}
					if (len(cand.Noise) > 0 || len(cand.Spec.ReqBodyNoise) > 0) &&
						!genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, liveRawLD, cand, filteredMocks, dynBaseOpts) {
						return false
					}
					if bgPausedRefuse && (nonExactClosedWrite || genericOutsideMockBelongsToNoTest(mockDb, cand) || integrations.InBackground(mockDb, cand.Name)) {
						return false
					}
					if isExactOrMaskedMatch(cand, reqBuff) {
						if genericMockHasRequestMask(cand) && genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRawLD, dynBaseOpts) {
							return false
						}
						return true
					}
					if integrations.BorrowedByChangedCall(mockDb, cand.Name, dynamicval.VerdictUnclear) {
						return false
					}
					if !genericExactMatching(mockDb) && !lastDoorHandshake && m0OpenTestBinaryFallbackBlocked(mockDb, cand, liveRawLD, reqBuff) {
						return false
					}
					if lastDoorHandshake || !genericExactMatching(mockDb) {
						return true
					}
					if isReadReq() && isTDSReadPacketBuf(reqBuff) &&
						!genericMockHasRequestMask(cand) &&
						(genericOutsideMockBelongsToNoTest(mockDb, cand) || integrations.InBackground(mockDb, cand.Name)) &&
						genericWriteListHasNewNonDateID(cand, liveRawLD, dynBaseOpts) {
						return false
					}
					if !genericAllowChangedValue(mockDb, cand, dynamicval.VerdictUnclear, dynamicval.KindNone, false, !isReadReq()) {
						return false
					}
					if !integrations.IsOutsideTest(mockDb) && !integrations.OutsideTestView(mockDb) && isGenericOpenTestOwnedMock(mockDb, cand) {
						if genericOpenOwnRule5Refuses(mockDb, cand, liveRawLD, nil, filteredMocks, &ldRule5) {
							return false
						}
					}
					return true
				}
				if !mockReplay && len(filteredMocks) > 0 {
					if idx := findExactMatchOutcomeFiltered(filteredMocks, reqBuff, lastDoorAllowed); idx != -1 {
						lastDoorCand = filteredMocks[idx]
					} else {
						if idx := findBinaryMatchFiltered(filteredMocks, reqBuff, liveRawLD, 0.9, lastDoorAllowed); idx != -1 {
							lastDoorCand = filteredMocks[idx]
						}
					}
				}
				if !mockReplay && lastDoorCand == nil {
					ldBg := bgDoorUnfiltered
					if isReadReq() && !lastDoorHandshake && !genericShapeBucketRAMTooSmall(mockDb, len(ldBg)) &&
						tryGenericShapeBucketReadCanFastRefuse(ctx, mockDb, reqBuff, liveRawLD, dynBaseOpts, "ldread", ldBg) {
						ldBg = nil
					} else if !isReadReq() && !lastDoorHandshake && !genericShapeBucketRAMTooSmall(mockDb, len(ldBg)) &&
						tryGenericShapeBucketWriteCanFastRefuse(ctx, mockDb, reqBuff, liveRawLD, dynBaseOpts, "ldwrite", ldBg) {
						ldBg = nil
					}
					ldBgTag := "ld_bg_all"
					if !lastDoorHandshake && genericExactMatching(mockDb) && bgIdx == -1 && len(ldBg) >= 16 && !outsideRuleABypassFastPathForTest.Load() {
						if echoSt, echoEp, _, _ := getGenericDynamicEcho(mockDb); echoSt != nil {
							if bgFast := echoSt.getOrBuildSharedBgFastIndex(ctx, mockDb, echoEp, ldBg); bgFast != nil {
								if isReadReq() {
									ldBg = bgFast.lastDoorReadEligible
									ldBgTag = "ld_bg_r"
								} else {
									ldBg = bgFast.lastDoorWriteEligible
									ldBgTag = "ld_bg_w"
								}
							}
						}
					}
					if !lastDoorHandshake && len(ldBg) > genericBodyKeyMinPoolSize {
						if narrowedLD, okLD := narrowGenericCandidatesByBodyKey(ctx, logger, mockDb, ldBgTag, ldBg, reqBuff, !isReadReq(), nil); okLD {
							ldBg = narrowedLD
						}
					}
					unfilteredAvail := make([]*models.Mock, 0, len(ownUnfiltered)+len(ldBg))
					unfilteredAvail = append(unfilteredAvail, ownUnfiltered...)
					unfilteredAvail = append(unfilteredAvail, ldBg...)
					if len(unfilteredAvail) > 0 {
						idx := findExactMatchOutcomeFiltered(unfilteredAvail, reqBuff, lastDoorAllowed)
						if idx == -1 {
							idx = findBinaryMatchFilteredWithHitShared(ctx, mockDb, "ld_unf", unfilteredAvail, reqBuff, liveRawLD, 0.4, lastDoorAllowed, nil, nil, nil)
						}
						if idx != -1 {
							lastDoorCand = unfilteredAvail[idx]
							lastDoorInBg = idx >= len(ownUnfiltered)
						}
					}
				}
				if lastDoorCand != nil && ctx.Err() == nil {
					if !judgeMockRefusedByClosedList(ctx, mockDb, lastDoorCand, filteredMocks, reqBuff, dynBaseOpts) {
						responseMock := make([]models.Payload, len(lastDoorCand.Spec.GenericResponses))
						copy(responseMock, lastDoorCand.Spec.GenericResponses)
						responseMock = rewriteAMQP091ResponseChannel(lastDoorCand.Spec.GenericRequests, reqBuff, responseMock)
						updatedMock := *lastDoorCand
						updatedMock.TestModeInfo.IsFiltered = false
						updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
						if !genericFinalMayServe(mockDb, lastDoorCand, reqBuff, nil) {
							markRefused(&refused, lastDoorCand)
							continue
						}
						var consumedOK bool
						if lastDoorInBg {
							consumedOK = consumeGenericMock(serving, mockDb, lastDoorCand, &updatedMock, useOutsidePool, false)
						} else {
							consumedOK = consumeOwnAndRecordLive(serving, mockDb, lastDoorCand, &updatedMock, useOutsidePool, outside, reqBuff, reqKey)
						}
						if !consumedOK {
							markRefused(&refused, lastDoorCand)
							continue
						}
						stateServed(ctx, lastDoorCand, reqBuff)
						invalidateGenericStagedSnapshotForDB(mockDb)
						if lastDoorInBg {
							noteGenericBgServed(logger, mockDb, lastDoorCand)
						}
						noteGenericLastDoorServe(logger, mockDb, updatedMock.Name)
						logger.Debug("Last-door fallback served released candidate", zap.String("Mock", updatedMock.Name))
						return true, responseMock, nil
					}
				}
				// Pure AMQP 0-9-1 client heartbeat never needs a recording:
				// checked AFTER normal doors so a recorded [heartbeat] ->
				// [heartbeat, basic.deliver M] is always delivered first.
				if isAMQP091PureHeartbeat(reqBuff) {
					return true, amqp091HeartbeatPayload(), nil
				}
				if !outside && len(ownExact) >= 2 {
					if echoSt, echoEp, echoSc, echoHasSc := getGenericDynamicEcho(mockDb); echoSt != nil && echoHasSc {
						total := totalBytes(reqBuff)
						if total > 0 && total <= maxGenericDynamicValBytes {
							lp := getOrPrepareLivePayload(ctx, joinChunksBounded(reqBuff, total))
							if lp != nil {
								advanceSkippedFreeTextCursor(ownExact, echoSt, echoEp, echoSc, echoHasSc, lp, nil)
							}
						}
					}
				}
				return false, nil, nil
			}

			if outside && isGenericOutsideWriteRequest(mockDb, reqBuff) {
				nowClock := integrations.AppClockNow(mockDb, time.Now())
				appStartCutoff := genericAppStartCutoff(mockDb)
				outsideClockDate := reqBuffContainsDateCandidate(reqBuff) &&
					(poolHasClockShiftedDate(filteredMocks, reqBuff, nowClock) || poolHasClockShiftedDate(unfilteredMocks, reqBuff, nowClock))
				var matched *models.Mock
				slowBareLeaveUnspent := false
				slowBareHandled := false
				if !mockReplayOutside {
					sentReqSlow := newSentRequest(reqBuff)
					skipOwnedSlow := !genericBeforeFirstTest(mockDb)
					bareBuckets := []genericBareReceiptBucket{
						{bucket: filteredMocks},
						{bucket: unfilteredMocks},
					}
					if rawSpent := integrations.SpentBackground(mockDb, models.GENERIC); len(rawSpent) > 0 {
						bareBuckets = append(bareBuckets, genericBareReceiptBucket{bucket: rawSpent, alreadySpent: true})
					}
					if bm, leaveUnspent, okB := pickOutsideBareReceiptExactMulti(mockDb, bareBuckets, sentReqSlow, refused, nil, appStartCutoff, skipOwnedSlow); okB {
						if !outsideClockDate || !deferLiteralExactForClockShift(bm, reqBuff, nowClock) {
							matched = bm
							slowBareLeaveUnspent = leaveUnspent
							slowBareHandled = true
						}
					}
				}
				if !slowBareHandled {
					if idx := findLiteralExactMatch(filteredMocks, reqBuff); idx != -1 {
						cand := filteredMocks[idx]
						if !outsideClockDate || !deferLiteralExactForClockShift(cand, reqBuff, nowClock) {
							matched = cand
						}
					}
					if matched == nil {
						if idx := findLiteralExactMatch(unfilteredMocks, reqBuff); idx != -1 {
							cand := unfilteredMocks[idx]
							if !outsideClockDate || !deferLiteralExactForClockShift(cand, reqBuff, nowClock) {
								matched = cand
							}
						}
					}
				}
				var spentBg []*models.Mock
				if matched == nil {
					if rawSpent := integrations.SpentBackground(mockDb, models.GENERIC); len(rawSpent) > 0 {
						for _, m := range rawSpent {
							if m != nil && !isRefusedMock(refused, m) {
								spentBg = append(spentBg, m)
							}
						}
						if idx := findLiteralExactMatch(spentBg, reqBuff); idx != -1 {
							cand := spentBg[idx]
							if !outsideClockDate || !deferLiteralExactForClockShift(cand, reqBuff, nowClock) {
								matched = cand
							}
						}
					}
				}
				changedOutsideMatch := false
				outsideExhausted := slowBareLeaveUnspent
				outsideRefusePause := false
				var outsideBindings []genericDynamicBinding
				var outsideScopeKey genericDynamicScopeKey
				var outsideHasScope bool
				exactIsUsed := !slowBareHandled && matched != nil && (integrations.IsRecordingUsed(mockDb, matched) || isOutsideServedOnDB(mockDb, matched) || wasBgMockServed(mockDb, matched))
				pause0Repeat := !appStartCutoff.IsZero() && exactIsUsed && isBeforeAppStartCutoff(matched, appStartCutoff)
				if (matched == nil || (exactIsUsed && !pause0Repeat)) && !outsideClockDate {
					if respDisk, okDisk := tryGenericOutsideExactDiskMock(ctx, logger, mockDb, reqBuff, newSentRequest(reqBuff), false); okDisk {
						return true, respDisk, nil
					}
				}
				if matched == nil || exactIsUsed {
					if spentBg == nil {
						if rawSpent := integrations.SpentBackground(mockDb, models.GENERIC); len(rawSpent) > 0 {
							for _, m := range rawSpent {
								if m != nil && !isRefusedMock(refused, m) {
									spentBg = append(spentBg, m)
								}
							}
						}
					}
					poolCands := make([]*models.Mock, 0, len(filteredMocks)+len(unfilteredMocks)+len(spentBg))
					var seenPool map[*models.Mock]struct{}
					if len(spentBg) > 0 {
						seenPool = make(map[*models.Mock]struct{}, len(filteredMocks)+len(unfilteredMocks)+len(spentBg))
					}
					addPoolCand := func(m *models.Mock) {
						if m == nil {
							return
						}
						if seenPool != nil {
							if _, dup := seenPool[m]; dup {
								return
							}
							seenPool[m] = struct{}{}
						}
						poolCands = append(poolCands, m)
					}
					for _, m := range filteredMocks {
						addPoolCand(m)
					}
					for _, m := range unfilteredMocks {
						addPoolCand(m)
					}
					for _, m := range spentBg {
						addPoolCand(m)
					}
					if matched == nil && genericIsNonExactWindowClosed(mockDb) && len(poolCands) > 0 {
						var closedOwn []*models.Mock
						for _, m := range poolCands {
							if m == nil || isRefusedMock(refused, m) {
								continue
							}
							if isNonExactClosedWindowOwnCandidate(mockDb, m) {
								closedOwn = append(closedOwn, m)
							}
						}
						if len(closedOwn) > 0 {
							if !dynBaseOptsReady {
								dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
								dynBaseOptsReady = true
							}
							dynOut := findDynamicValMatchOutcomeWithOptsClosedOwn(ctx, closedOwn, reqBuff, mockDb, dynBaseOpts, logger)
							if dynOut.index != -1 {
								matched = closedOwn[dynOut.index]
								outsideBindings = dynOut.bindings
								outsideScopeKey = dynOut.scopeKey
								outsideHasScope = dynOut.hasScope
								changedOutsideMatch = true
							}
						}
					}
					if (matched == nil || exactIsUsed) && len(poolCands) > 0 {
						if !dynBaseOptsReady {
							dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
							dynBaseOptsReady = true
						}
						writeCtx := ctx
						var sbeWriteClaim *genericShapeBucketStoreClaim
						if !exactIsUsed && !pause0Repeat {
							claimEcho, claimEp, _, _ := getGenericDynamicEcho(mockDb)
							claimEp = outsideWriteClaimEpoch(mockDb, claimEp)
							writeCtx, sbeWriteClaim = withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
								if ctx != nil && ctx.Err() != nil {
									return false
								}
								if !genericFinalMayServe(mockDb, cand, reqBuff, nil) {
									return false
								}
								if !tryClaimOutsideServedOnDB(mockDb, cand) {
									return false
								}
								if claimEcho != nil && !claimEcho.tryClaimOutsideWrite(claimEp, genericRefusedKey(cand)) {
									unclaimOutsideServedOnDB(mockDb, cand)
									return false
								}
								upd := *cand
								upd.TestModeInfo.IsFiltered = false
								upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
								if !consumeGenericMock(serving, mockDb, cand, &upd, true, false) {
									if claimEcho != nil {
										claimEcho.releaseOutsideWriteClaim(claimEp, genericRefusedKey(cand))
									}
									unclaimOutsideServedOnDB(mockDb, cand)
									return false
								}
								markOutsideServedOnDB(mockDb, cand)
								return true
							})
						}
						altMatched, altExhausted, altRefusePause, altExactSwitchOK, altBindings, altScope, altHasScope := matchOutsideChangedWrite(writeCtx, logger, mockDb, reqBuff, poolCands, refused, nil, dynBaseOpts)
						if err := ctx.Err(); err != nil {
							return false, nil, err
						}
						crossesAppStart := pause0Repeat && altMatched != nil && !isBeforeAppStartCutoff(altMatched, appStartCutoff)
						poolOnce := genericMockSpendsAsS12Pool(mockDb, matched)
						allowExactDataRepeat := !poolOnce && (genericIsAtAppStart(mockDb, false) || integrations.IsSingleAnswerBytesReceiptOnly(integrations.OutsideAnswerKindGeneric, genericCanonicalAnswerBytesForPause(matched)))
						if altRefusePause {
							if !exactIsUsed || !allowExactDataRepeat {
								outsideRefusePause = true
							} else {
								outsideExhausted = true
							}
						} else if altMatched != nil && !crossesAppStart && (!exactIsUsed || (!altExhausted && altExactSwitchOK)) {
							matched = altMatched
							outsideExhausted = altExhausted
							outsideBindings = altBindings
							outsideScopeKey = altScope
							outsideHasScope = altHasScope
							changedOutsideMatch = true
						} else if exactIsUsed {
							if allowExactDataRepeat {
								outsideExhausted = true
							} else {
								outsideRefusePause = true
							}
						}
						if sbeWriteClaim != nil && sbeWriteClaim.claimed != nil && sbeWriteClaim.claimed == matched {
							outsideExhausted = true
						}
					}
				}
				if outsideRefusePause {
					return false, nil, nil
				}
				if matched != nil {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
						markRefused(&refused, matched)
						continue
					}
					var claimEcho *genericDynamicEchoState
					var claimEp uint64
					if !outsideExhausted {
						claimEcho, claimEp, _, _ = getGenericDynamicEcho(mockDb)
						claimEp = outsideWriteClaimEpoch(mockDb, claimEp)
						if !tryClaimOutsideServedOnDB(mockDb, matched) {
							markRefused(&refused, matched)
							continue
						}
						if claimEcho != nil && !claimEcho.tryClaimOutsideWrite(claimEp, genericRefusedKey(matched)) {
							unclaimOutsideServedOnDB(mockDb, matched)
							markRefused(&refused, matched)
							continue
						}
					}
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !outsideExhausted {
						if !consumeGenericMock(serving, mockDb, matched, &updatedMock, true, false) {
							if claimEcho != nil {
								claimEcho.releaseOutsideWriteClaim(claimEp, genericRefusedKey(matched))
							}
							unclaimOutsideServedOnDB(mockDb, matched)
							markRefused(&refused, matched)
							continue
						}
						markOutsideServedOnDB(mockDb, matched)
					}
					stateServed(ctx, matched, reqBuff)
					noteGenericBgServed(logger, mockDb, matched)
					if changedOutsideMatch {
						if claimEcho != nil && outsideHasScope && len(outsideBindings) > 0 {
							claimEcho.recordBindings(claimEp, outsideScopeKey, outsideBindings)
						}
						noteGenericOutsideWriteServe(logger, mockDb, genericOutsideWriteShape(reqBuff), updatedMock.Name)
					}
					return true, responseMock, nil
				}
				if outside && !mockReplayOutside {
					if !dynBaseOptsReady {
						dynBaseOpts = integrations.DynamicValOptions(mockDb, time.Time{})
					}
					if respA, okA := outsideRuleASecondLook(ctx, logger, mockDb, reqBuff, filteredMocks, unfilteredMocks, dynBaseOpts, false); okA {
						return true, respA, nil
					}
				}
				return false, nil, nil
			}

			index, _ := findExactMatchOutcome(filteredMocks, reqBuff, false)
			if index == -1 && (outside || integrations.OutsideTestView(mockDb)) {
				if unfIdx, _ := findExactMatchOutcome(unfilteredMocks, reqBuff, false); unfIdx != -1 {
					if err := ctx.Err(); err != nil {
						return false, nil, err
					}
					matched := unfilteredMocks[unfIdx]
					if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
						markRefused(&refused, matched)
						continue
					}
					responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
					copy(responseMock, matched.Spec.GenericResponses)
					updatedMock := *matched
					updatedMock.TestModeInfo.IsFiltered = false
					updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
					if !consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false) {
						markRefused(&refused, matched)
						continue
					}
					stateServed(ctx, matched, reqBuff)
					logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
					return true, responseMock, nil
				}
				if respDisk, okDisk := tryGenericOutsideExactDiskMock(ctx, logger, mockDb, reqBuff, newSentRequest(reqBuff), isReadReq()); okDisk {
					return true, respDisk, nil
				}
			}
			var m0LiveRaw []byte
			var m0Allow func(*models.Mock) bool
			if total := totalBytes(reqBuff); total > 0 && total <= maxGenericDynamicValBytes {
				m0LiveRaw = joinChunksBounded(reqBuff, total)
				m0Allow = func(cand *models.Mock) bool {
					return !m0OpenTestBinaryFallbackBlocked(mockDb, cand, m0LiveRaw, reqBuff)
				}
			}
			if index == -1 {
				if m0Allow != nil {
					index = findBinaryMatchFiltered(filteredMocks, reqBuff, m0LiveRaw, 0.9, m0Allow)
				} else {
					index = findBinaryMatch(filteredMocks, reqBuff, 0.9)
				}
			}

			// Concurrency note for both branches below: see HTTP's
			// updateMock — filteredMocks[index] / unfilteredMocks[index]
			// are pointers into the shared mock pool, so we mutate a
			// fresh copy rather than the pool pointer and pass the copy
			// to consumeGenericMock.
			if index != -1 {
				if err := ctx.Err(); err != nil {
					return false, nil, err
				}
				matched := filteredMocks[index]
				if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
					markRefused(&refused, matched)
					continue
				}
				responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
				copy(responseMock, matched.Spec.GenericResponses)
				updatedMock := *matched
				updatedMock.TestModeInfo.IsFiltered = false
				updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				isUpdated := consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false)
				if !isUpdated {
					markRefused(&refused, matched)
					continue
				}
				stateServed(ctx, matched, reqBuff)
				if outside && !isExactOrMaskedMatch(matched, reqBuff) {
					noteGenericOutsideServe(logger, mockDb, updatedMock.Name)
				}
				logger.Debug("Filtered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
				return true, responseMock, nil
			}

			index, _ = findExactMatchOutcome(unfilteredMocks, reqBuff, false)
			if index == -1 {
				if m0Allow != nil {
					index = findBinaryMatchFiltered(unfilteredMocks, reqBuff, m0LiveRaw, 0.4, m0Allow)
				} else {
					index = findBinaryMatch(unfilteredMocks, reqBuff, 0.4)
				}
			}
			if index != -1 {
				if err := ctx.Err(); err != nil {
					return false, nil, err
				}
				matched := unfilteredMocks[index]
				if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
					markRefused(&refused, matched)
					continue
				}
				responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
				copy(responseMock, matched.Spec.GenericResponses)
				updatedMock := *matched
				updatedMock.TestModeInfo.IsFiltered = false
				updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				isUpdated := consumeGenericMock(serving, mockDb, matched, &updatedMock, useOutsidePool, false)
				if !isUpdated {
					markRefused(&refused, matched)
					continue
				}
				stateServed(ctx, matched, reqBuff)
				if outside && !isExactOrMaskedMatch(matched, reqBuff) {
					noteGenericOutsideServe(logger, mockDb, updatedMock.Name)
				}
				logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
				return true, responseMock, nil
			}
			return false, nil, nil
		}
	}
}

// findAnsweredOwnEqual checks Door (b): whether the open test has an
// already-answered own recording that previously served the exact SAME LIVE
// call bytes reqBuff in this test, returning the last such recording. Never
// matches recorded bytes of a mock taken by a different live look-alike call,
// and never runs outside a test.
func findAnsweredOwnEqual(mockDb integrations.MockMemDb, reqBuff [][]byte, reqKey uint64) (*models.Mock, bool) {
	return lookupAnsweredOwnLive(mockDb, reqBuff, reqKey)
}

func isGenericReadRequestWithDB(mockDb integrations.MockMemDb, reqBuff [][]byte) bool {
	if isGenericReadRequest(reqBuff) {
		return true
	}
	return isKnownPreparedSelectExecute(mockDb, reqBuff)
}

func startsWithMQTTPublishPrefix(buf []byte, total int) bool {
	for len(buf) >= 2 && buf[0] == 0xc0 && buf[1] == 0x00 {
		buf = buf[2:]
		if total >= 2 {
			total -= 2
		}
	}
	if startsWithMQTTPublishPacket(buf) {
		return true
	}
	if len(buf) < 4 || (buf[0]&0xf0) != 0x30 {
		return false
	}
	qos := (buf[0] >> 1) & 0x03
	if qos == 3 {
		return false
	}
	remLen, mult, pos := 0, 1, 1
	for i := 0; i < 4; i++ {
		if pos >= len(buf) {
			return false
		}
		b := buf[pos]
		pos++
		remLen += int(b&0x7f) * mult
		if b&0x80 == 0 {
			break
		}
		if i == 3 {
			return false
		}
		mult *= 128
	}
	if remLen < 2 || pos+remLen > total {
		return false
	}
	if pos+2 > len(buf) {
		return false
	}
	topicLen := int(binary.BigEndian.Uint16(buf[pos : pos+2]))
	if topicLen == 0 || pos+2+topicLen > len(buf) || pos+2+topicLen > pos+remLen {
		return false
	}
	if qos > 0 && 2+topicLen+2 > remLen {
		return false
	}
	return utf8.Valid(buf[pos+2 : pos+2+topicLen])
}

func cypherHasMutatingClause(cypher string) bool {
	if isBoltReadOnlyMatch(cypher) {
		return false
	}
	var cur strings.Builder
	inSingle, inDouble, inBacktick := false, false, false
	checkWord := func() bool {
		if cur.Len() == 0 {
			return false
		}
		w := strings.ToUpper(cur.String())
		cur.Reset()
		switch w {
		case "CREATE", "MERGE", "SET", "DELETE", "DETACH", "REMOVE":
			return true
		}
		return false
	}
	for i := 0; i < len(cypher); i++ {
		c := cypher[i]
		if inSingle {
			if c == '\\' && i+1 < len(cypher) {
				i++
			} else if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(cypher) {
				i++
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			continue
		}
		switch c {
		case '\'':
			if checkWord() {
				return true
			}
			inSingle = true
		case '"':
			if checkWord() {
				return true
			}
			inDouble = true
		case '`':
			if checkWord() {
				return true
			}
			inBacktick = true
		default:
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				cur.WriteByte(c)
			} else if checkWord() {
				return true
			}
		}
	}
	return checkWord()
}

func extractLeadingBoltRunCypher(buf []byte) (string, bool) {
	if len(buf) < 5 {
		return "", false
	}
	chunkLen := int(binary.BigEndian.Uint16(buf[0:2]))
	if chunkLen < 3 {
		return "", false
	}
	chunkEnd := 2 + chunkLen
	if chunkEnd > len(buf) {
		chunkEnd = len(buf)
	}
	msg := buf[2:chunkEnd]
	// PackStream tiny struct (0xb0..0xbf) with RUN tag 0x10.
	if len(msg) < 3 || (msg[0]&0xf0) != 0xb0 || msg[1] != 0x10 {
		return "", false
	}
	b := msg[2]
	var slen, off int
	switch {
	case (b & 0xf0) == 0x80:
		slen, off = int(b&0x0f), 3
	case b == 0xd0 && len(msg) >= 4:
		slen, off = int(msg[3]), 4
	case b == 0xd1 && len(msg) >= 5:
		slen, off = int(binary.BigEndian.Uint16(msg[3:5])), 5
	case b == 0xd2 && len(msg) >= 7:
		slen, off = int(binary.BigEndian.Uint32(msg[3:7])), 7
	default:
		return "", false
	}
	if slen <= 0 || off >= len(msg) {
		return "", false
	}
	end := off + slen
	if end > len(msg) {
		end = len(msg)
	}
	if !utf8.Valid(msg[off:end]) {
		return "", false
	}
	return string(msg[off:end]), true
}

func parseLeadingRESPCommand(buf []byte) (string, bool) {
	if len(buf) < 8 || buf[0] != '*' {
		return "", false
	}
	nl1 := bytes.Index(buf, []byte("\r\n"))
	if nl1 < 2 || nl1 > 12 {
		return "", false
	}
	if !isPlainNumericWord(string(buf[1:nl1])) {
		return "", false
	}
	rest := buf[nl1+2:]
	if len(rest) < 4 || rest[0] != '$' {
		return "", false
	}
	nl2 := bytes.Index(rest, []byte("\r\n"))
	if nl2 < 2 || nl2 > 8 {
		return "", false
	}
	cmdLen, err := strconv.Atoi(string(rest[1:nl2]))
	if err != nil || cmdLen <= 0 || cmdLen > 32 {
		return "", false
	}
	cmdOff := nl2 + 2
	if cmdOff+cmdLen+2 > len(rest) || rest[cmdOff+cmdLen] != '\r' || rest[cmdOff+cmdLen+1] != '\n' {
		return "", false
	}
	return string(rest[cmdOff : cmdOff+cmdLen]), true
}

func isRESPAllReadCommands(buf []byte) bool {
	pos := 0
	cmdCount := 0
	for pos < len(buf) {
		if buf[pos] != '*' {
			return false
		}
		nl := bytes.Index(buf[pos:], []byte("\r\n"))
		if nl < 2 || nl > 12 {
			return false
		}
		argc, err := strconv.Atoi(string(buf[pos+1 : pos+nl]))
		if err != nil || argc < 1 || argc > 4096 {
			return false
		}
		pos += nl + 2
		cmd := ""
		subcmd := ""
		for k := 0; k < argc; k++ {
			if pos >= len(buf) || buf[pos] != '$' {
				return false
			}
			bnl := bytes.Index(buf[pos:], []byte("\r\n"))
			if bnl < 2 || bnl > 12 {
				return false
			}
			argLen, err := strconv.Atoi(string(buf[pos+1 : pos+bnl]))
			if err != nil || argLen < 0 {
				return false
			}
			argStart := pos + bnl + 2
			if argStart+argLen+2 > len(buf) || buf[argStart+argLen] != '\r' || buf[argStart+argLen+1] != '\n' {
				return false
			}
			switch k {
			case 0:
				cmd = strings.ToLower(string(buf[argStart : argStart+argLen]))
			case 1:
				subcmd = strings.ToLower(string(buf[argStart : argStart+argLen]))
			}
			pos = argStart + argLen + 2
		}
		switch cmd {
		case "get", "mget", "hget", "hgetall", "hmget", "hkeys", "hvals", "hlen", "hexists", "hstrlen",
			"lrange", "lindex", "llen", "smembers", "sismember", "smismember", "scard", "sinter", "sunion", "sdiff", "srandmember",
			"zrange", "zrangebyscore", "zrevrange", "zrevrangebyscore", "zrangebylex", "zscore", "zmscore", "zcard", "zrank", "zrevrank", "zcount",
			"xrange", "xrevrange", "xlen", "json.get",
			"exists", "ttl", "pttl", "scan", "hscan", "sscan", "zscan", "type", "strlen", "getrange",
			"bitcount", "getbit", "pfcount", "geopos", "geodist", "keys",
			"auth", "ping", "hello", "client", "info", "echo", "time", "dbsize", "command", "select", "readonly":
		case "cluster":
			switch subcmd {
			case "slots", "nodes", "info", "shards", "keyslot", "countkeysinslot", "getkeysinslot", "links", "myid", "myshardid":
			default:
				return false
			}
		default:
			return false
		}
		cmdCount++
	}
	return cmdCount > 0 && pos == len(buf)
}

func genericOutsideWriteShape(reqBuff [][]byte) string {
	const maxInspect = 1024
	var buf []byte
	for _, ch := range reqBuff {
		if len(buf) >= maxInspect {
			break
		}
		rem := maxInspect - len(buf)
		if len(ch) > rem {
			buf = append(buf, ch[:rem]...)
			break
		}
		buf = append(buf, ch...)
	}
	if len(buf) == 0 {
		return "generic_write"
	}
	if proto, _, ok := extractStrictWriteTarget(buf); ok {
		if proto == 1 {
			return "mqtt:publish"
		}
		return "stomp:send"
	}
	if frames, ok := parseAMQP091Frames(buf); ok && len(frames) > 0 {
		return "amqp:publish"
	}
	if op, ok := parseLDAPBERRequestOp(buf); ok {
		return "ldap:" + strconv.Itoa(int(op))
	}
	if buf[0] == 0x80 && len(buf) >= 24 {
		return "memcached:" + strconv.Itoa(int(buf[1]))
	}
	if cmd, ok := parseLeadingRESPCommand(buf); ok {
		if len(cmd) > 0 && len(cmd) <= 16 {
			allAlpha := true
			for i := 0; i < len(cmd); i++ {
				c := cmd[i]
				if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '_' && c != '-' {
					allAlpha = false
					break
				}
			}
			if allAlpha {
				return "resp:" + strings.ToLower(cmd)
			}
		}
		return "resp"
	}
	trimmed := bytes.TrimSpace(buf)
	if len(trimmed) > 0 && utf8.Valid(trimmed) {
		if trimmed[0] == '{' || trimmed[0] == '[' {
			return "json"
		}
		if fields := strings.Fields(stripLeadingSQLComments(string(trimmed))); len(fields) > 0 {
			switch strings.ToLower(fields[0]) {
			case "insert", "update", "delete", "replace", "create", "alter", "drop",
				"truncate", "merge", "upsert", "pub", "hpub", "publish", "send",
				"put", "post", "patch", "set", "del", "exec", "eval", "call",
				"write", "begin", "commit", "rollback":
				return "text:" + strings.ToLower(fields[0])
			}
		}
		return "text"
	}
	return "generic_write"
}

// isGenericOutsideWriteRequest narrowly classifies explicit mutating write
// requests for outside-of-test changed-write enforcement (MQTT PUBLISH, STOMP
// SEND, AMQP basic.publish, LDAP Modify/Add/Del/ModifyDN, CQL BATCH and
// explicit DML/DDL QUERY, Bolt mutating RUN, Memcached binary writes,
// Redis RESP writes, and explicit SQL/JSON write commands). Opaque binary
// probes, session SET commands, and unrecognized calls return false so reads
// and polls keep their existing outside-test behavior.
func isGenericOutsideWriteRequest(mockDb integrations.MockMemDb, reqBuff [][]byte) bool {
	if integrations.MockReplaySession(mockDb) || len(reqBuff) == 0 || isGenericReadRequestWithDB(mockDb, reqBuff) {
		return false
	}
	const maxInspect = 65536
	total := totalBytes(reqBuff)
	var buf []byte
	for _, ch := range reqBuff {
		if len(buf) >= maxInspect {
			break
		}
		remain := maxInspect - len(buf)
		if len(ch) > remain {
			buf = append(buf, ch[:remain]...)
			break
		}
		buf = append(buf, ch...)
	}
	return isGenericProvenWriteRaw(buf, total)
}

// isGenericProvenWriteRaw classifies explicit mutating write payloads
// recognized by Generic's protocol parsers (MQTT PUBLISH, STOMP SEND, TDS DML,
// AMQP basic.publish, LDAP write ops, Memcached binary write opcodes, CQL
// BATCH/DML, Bolt mutating RUN, Redis RESP write verbs, and explicit SQL/JSON
// write commands). Reads, session SETs, and unknown text/binary protocols
// return false.
func isGenericProvenWriteRaw(buf []byte, total int) bool {
	if len(buf) == 0 {
		return false
	}
	const maxInspect = 65536
	if len(buf) > maxInspect {
		buf = buf[:maxInspect]
	}
	if total < len(buf) {
		total = len(buf)
	}
	if startsWithMQTTPublishPrefix(buf, total) || startsWithSTOMPSendFrame(buf) || isTDSOutsideWritePacket(buf) {
		return true
	}
	if frames, ok := parseAMQP091Frames(buf); ok {
		for _, f := range frames {
			if f.frameType == 1 && len(f.payload) >= 4 && f.payload[0] == 0x00 && f.payload[1] == 0x3c && f.payload[2] == 0x00 && f.payload[3] == 0x28 {
				return true
			}
		}
	} else if total > len(buf) {
		for _, f := range parseLeadingAMQP091Frames(buf) {
			if f.frameType == 1 && len(f.payload) >= 4 && f.payload[0] == 0x00 && f.payload[1] == 0x3c && f.payload[2] == 0x00 && f.payload[3] == 0x28 {
				return true
			}
		}
	}
	if op, ok := parseLDAPBERRequestOp(buf); ok && (op == 0x66 || op == 0x68 || op == 0x4a || op == 0x6c) {
		return true
	}
	// Memcached binary protocol request magic 0x80 with explicit write opcodes.
	if len(buf) >= 24 && buf[0] == 0x80 {
		switch buf[1] {
		case 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x08, 0x0e, 0x0f,
			0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x18, 0x19, 0x1a, 0x1c:
			return true
		}
	}
	cql := buf
	cqlUnwrapped := false
	if inner, ok := unwrapCassandraV5Frames(buf); ok {
		cql = inner
		cqlUnwrapped = true
	} else if total > len(buf) && len(buf) >= 15 {
		hdr24 := uint32(buf[0]) | uint32(buf[1])<<8 | uint32(buf[2])<<16
		payloadLen := int(hdr24 & 0x1ffff)
		if hdr24>>18 == 0 && payloadLen >= 9 && buf[6] == 0x05 && (buf[7]&^0x0f) == 0 {
			cql = buf[6:]
			cqlUnwrapped = true
		}
	}
	op, okCQL := parseCassandraRequestOpcode(cql)
	if !okCQL && len(cql) >= 9 && cql[0] >= 0x03 && cql[0] <= 0x05 && (cql[1]&^0x0f) == 0 {
		bodyLen := uint64(binary.BigEndian.Uint32(cql[5:9]))
		if bodyLen+9 == uint64(total) || (cqlUnwrapped && total > len(buf)) {
			op, okCQL = cql[4], true
		}
	}
	if okCQL {
		if op == 0x0d { // CQL BATCH
			return true
		}
		if op == 0x07 && len(cql) >= 13 { // CQL QUERY with explicit mutating DML/DDL verb
			qLen := int(binary.BigEndian.Uint32(cql[9:13]))
			if qLen > 0 {
				qEnd := 13 + qLen
				if qEnd > len(cql) {
					qEnd = len(cql)
				}
				qLine := stripLeadingSQLComments(string(cql[13:qEnd]))
				if qFields := strings.Fields(qLine); len(qFields) > 0 {
					switch strings.ToLower(qFields[0]) {
					case "insert", "update", "delete", "batch", "create", "drop", "alter", "truncate":
						return true
					case "begin":
						for _, f := range qFields[1:] {
							if strings.EqualFold(f, "batch") {
								return true
							}
						}
					}
				}
			}
		}
	}
	if msgs, ok := parseBoltPackStreamMessages(buf); ok && len(msgs) > 0 {
		for _, m := range msgs {
			if m.tag == 0x10 && len(m.fields) > 0 {
				if cypher, okStr := m.fields[0].(string); okStr && cypherHasMutatingClause(cypher) {
					return true
				}
			}
		}
	} else if total > len(buf) {
		if cypher, okStr := extractLeadingBoltRunCypher(buf); okStr && cypherHasMutatingClause(cypher) {
			return true
		}
	}
	isWriteVerb := func(v string) bool {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "insert", "update", "delete", "upsert", "replace", "merge",
			"create", "drop", "alter", "truncate",
			"set", "mset", "setex", "psetex", "setnx", "expire", "pexpire",
			"add", "append", "prepend", "cas", "incr", "decr", "incrby", "decrby",
			"touch", "flush_all", "flushdb", "flushall", "rename", "unlink",
			"put", "post", "patch", "publish", "send", "del", "remove", "write",
			"lpush", "rpush", "lpop", "rpop", "hset", "hmset", "hdel",
			"sadd", "srem", "zadd", "zrem", "xadd":
			return true
		}
		return false
	}
	if cmd, okRESP := parseLeadingRESPCommand(buf); okRESP {
		return isWriteVerb(cmd)
	}
	trimmed := bytes.TrimSpace(trimIncompleteUTF8Tail(buf, total))
	if len(trimmed) == 0 || !utf8.Valid(trimmed) {
		return false
	}
	isSQLSessionSet := func(fields []string) bool {
		if len(fields) < 2 || !strings.EqualFold(fields[0], "set") {
			return false
		}
		switch strings.ToLower(fields[1]) {
		case "session", "local", "names", "time", "timezone", "time_zone",
			"search_path", "transaction", "constraints", "role",
			"character", "default", "catalog", "schema",
			"statement_timeout", "lock_timeout", "client_encoding",
			"standard_conforming_strings", "autocommit", "sql_mode":
			return true
		}
		return strings.Contains(fields[1], "=") ||
			(len(fields) >= 3 && (strings.HasPrefix(fields[2], "=") || strings.EqualFold(fields[2], "to")))
	}
	isWriteCommandText := func(s string) bool {
		cleaned := stripLeadingSQLComments(s)
		if nl := strings.IndexAny(cleaned, "\r\n"); nl >= 0 {
			cleaned = cleaned[:nl]
		}
		fields := strings.Fields(cleaned)
		if len(fields) == 0 || isSQLSessionSet(fields) {
			return false
		}
		return isWriteVerb(fields[0])
	}
	if trimmed[0] == '{' {
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) == nil && obj != nil {
			for _, k := range []string{"op", "operation", "action", "method", "cmd", "command", "type", "query"} {
				if raw, ok := obj[k]; ok {
					if s, ok := raw.(string); ok {
						if isWriteVerb(s) || isWriteCommandText(s) {
							return true
						}
					}
				}
			}
			return false
		}
		if kv, okKV := parseLeadingJSONScalars(trimmed); okKV && len(kv) > 0 {
			for _, k := range []string{"op", "operation", "action", "method", "cmd", "command", "type", "query"} {
				if raw, ok := kv[k]; ok {
					if s, okStr := raw.(string); okStr {
						if isWriteVerb(s) || isWriteCommandText(s) {
							return true
						}
					}
				}
			}
		}
		return false
	}
	return isWriteCommandText(string(trimmed))
}

func earlierRecordedGeneric(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return a != nil
	}
	ta, tb := a.Spec.ReqTimestampMock, b.Spec.ReqTimestampMock
	if !ta.IsZero() && !tb.IsZero() && !ta.Equal(tb) {
		return ta.Before(tb)
	}
	if ta.IsZero() != tb.IsZero() {
		return !ta.IsZero()
	}
	if a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
		return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
	}
	return a.Name < b.Name
}

func genericBeforeFirstTest(db integrations.MockMemDb) bool {
	if b, ok := db.(integrations.BeforeFirstTestChecker); ok {
		return b.BeforeFirstTest()
	}
	return true
}

// outsideMockOwnedByTest reports whether m is owned by a recorded test (via
// skipped-worker, TestOwnership, or recorded test window containment). Explicit
// worker/background/startup recordings, stated session recordings, and
// connection handshakes/logins are never classified as test-owned even when
// recorded inside a test window.
func outsideMockOwnedByTest(mockDb integrations.MockMemDb, m *models.Mock) bool {
	return outsideMockOwnedByTestWithHandshakeCache(mockDb, m, nil)
}

func outsideMockOwnedByTestWithHandshakeCache(mockDb integrations.MockMemDb, m *models.Mock, handshakeBySig map[genericReqPayloadSig]bool) bool {
	if m == nil || mockDb == nil {
		return false
	}
	root := unwrapGenericRootDB(mockDb)
	if integrations.IsSkippedWorkerMock(mockDb, m.Name) || integrations.IsSkippedWorkerMock(root, m.Name) {
		return true
	}
	if m.Name != "" && (integrations.IsWorkerScopeMock(mockDb, m.Name) || integrations.IsWorkerScopeMock(root, m.Name) ||
		integrations.InBackground(mockDb, m.Name) || integrations.InBackground(root, m.Name) ||
		integrations.IsExplicitWorkerOrStartupFor(mockDb, m.Name) || integrations.IsExplicitWorkerOrStartupFor(root, m.Name)) {
		return false
	}
	if m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimeSession {
		return false
	}
	owned := false
	if to, ok := mockDb.(integrations.TestOwnership); ok {
		if o, known := to.OwnedByTest(m); known && o {
			owned = true
		}
	} else if to, ok := root.(integrations.TestOwnership); ok {
		if o, known := to.OwnedByTest(m); known && o {
			owned = true
		}
	}
	if !owned && !m.Spec.ReqTimestampMock.IsZero() {
		if tw, ok := mockDb.(integrations.TestWindows); ok {
			if inside, known := tw.InRecordedTestWindow(m.Spec.ReqTimestampMock); known && inside {
				owned = true
			}
		} else if tw, ok := root.(integrations.TestWindows); ok {
			if inside, known := tw.InRecordedTestWindow(m.Spec.ReqTimestampMock); known && inside {
				owned = true
			}
		}
	}
	if !owned {
		return false
	}
	if handshakeBySig != nil {
		if sig, hasSig := genericSingleReqSig(m); hasSig {
			if hs, cached := handshakeBySig[sig]; cached {
				return !hs
			}
			hs := false
			if raw, ok := mockRecordedRawBounded(m); ok && isGenericOutsideHandshakeOrLogin(raw) {
				hs = true
			}
			handshakeBySig[sig] = hs
			return !hs
		}
	}
	if raw, ok := mockRecordedRawBounded(m); ok && isGenericOutsideHandshakeOrLogin(raw) {
		return false
	}
	return true
}

func filterOutsideNoTestOwnedWithSnap(mockDb integrations.MockMemDb, snap *genericOutsideSnapshot, list []*models.Mock) []*models.Mock {
	if len(list) == 0 || mockDb == nil {
		return list
	}
	if snap != nil && mockDb == unwrapGenericRootDB(mockDb) {
		if len(snap.getRootOwned(mockDb)) == 0 {
			return list
		}
	}
	var out []*models.Mock
	for i, m := range list {
		if snap.isOwnedByTest(mockDb, m) {
			if out == nil {
				out = make([]*models.Mock, 0, len(list)-1)
				out = append(out, list[:i]...)
			}
			continue
		}
		if out != nil {
			out = append(out, m)
		}
	}
	if out != nil {
		return out
	}
	return list
}

// genericOutsideMockBelongsToNoTest reports whether m belongs to no test,
// neither by mapping/filter/test-ownership nor by its recorded test window.
// Real app-startup Generic writes (MQTT PUBLISH / STOMP SEND on exchange n>=1)
// carry MetadataLifetimePerTest from exchangeLifetime(n) and are placed in the
// worker scope (ServeExactWorker) by replay's newExactPlan because no test's
// mapping lists them: they are allowed when recorded test windows, pool
// membership, or worker scope proves m lies outside every test (with
// OwnedByTest and InRecordedTestWindow always acting as strict vetoes so
// test-owned mocks and skipped-test reads in ServeExactWorkerSkipped stay
// refused); otherwise IsFiltered / perTest metadata / LifetimePerTest fail
// closed.
func genericOutsideMockBelongsToNoTest(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil {
		return false
	}
	root := unwrapGenericBaseDB(mockDb)
	if integrations.IsSkippedWorkerMock(mockDb, m.Name) || integrations.IsSkippedWorkerMock(root, m.Name) {
		return false
	}
	if to, ok := mockDb.(integrations.TestOwnership); ok {
		if owned, known := to.OwnedByTest(m); known && owned {
			return false
		}
	} else if to, ok := root.(integrations.TestOwnership); ok {
		if owned, known := to.OwnedByTest(m); known && owned {
			return false
		}
	}
	provenOutsideWindow := false
	checkTW := func(tw integrations.TestWindows) (inside, known bool) {
		if m.Spec.ReqTimestampMock.IsZero() {
			return false, false
		}
		return tw.InRecordedTestWindow(m.Spec.ReqTimestampMock)
	}
	if tw, ok := mockDb.(integrations.TestWindows); ok {
		if inside, known := checkTW(tw); known {
			if inside {
				return false
			}
			provenOutsideWindow = true
		}
	} else if tw, ok := root.(integrations.TestWindows); ok {
		if inside, known := checkTW(tw); known {
			if inside {
				return false
			}
			provenOutsideWindow = true
		}
	}
	if !provenOutsideWindow {
		if _, sched, hasSched := integrations.CurrentPauseIndex(root); hasSched && sched != nil && sched.Len() > 0 {
			if place := models.PlaceOf(m); !place.IsZero() {
				if _, _, owned := sched.OwnerOf(place, models.MockWindowEdgeSkew); owned {
					return false
				}
				provenOutsideWindow = true
			}
		}
	}
	provenWorker := integrations.IsWorkerScopeMock(mockDb, m.Name) || integrations.IsWorkerScopeMock(root, m.Name)
	provenByPool := false
	if pool, known := integrations.InPool(mockDb, m); known {
		if !pool && !provenWorker && (!provenOutsideWindow || genericBeforeFirstTest(mockDb)) {
			return false
		}
		provenByPool = pool
	} else if pool, known := integrations.InPool(root, m); known {
		if !pool && !provenWorker && (!provenOutsideWindow || genericBeforeFirstTest(mockDb)) {
			return false
		}
		provenByPool = pool
	}
	if provenOutsideWindow || provenByPool || provenWorker {
		return true
	}
	if m.TestModeInfo.IsFiltered {
		return false
	}
	if m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimePerTest {
		return false
	}
	if m.TestModeInfo.Lifetime == models.LifetimePerTest {
		return false
	}
	return true
}

// isGenericReadRequest reports whether reqBuff is a recognized idempotent read
// command, handshake, or keep-alive eligible to repeat its own last answer on
// Door (b). Writes, message deliveries, and opaque unrecognized exchanges
// return false so an extra call is refused rather than answered.
func isGenericReadRequest(reqBuff [][]byte) bool {
	if len(reqBuff) == 0 {
		return false
	}
	const maxInspect = 65536
	total := totalBytes(reqBuff)
	var buf []byte
	for _, ch := range reqBuff {
		if len(buf) >= maxInspect {
			break
		}
		remain := maxInspect - len(buf)
		if len(ch) > remain {
			buf = append(buf, ch[:remain]...)
			break
		}
		buf = append(buf, ch...)
	}
	if isGenericBinaryReadRequest(buf, reqBuff) {
		return true
	}
	// STOMP heartbeat keep-alive frames ("\n" or "\r\n").
	if total == len(buf) && (bytes.Equal(buf, []byte("\n")) || bytes.Equal(buf, []byte("\r\n"))) {
		return true
	}
	// Redis RESP array requests (including pipelines): return true only when
	// every command in the buffer is a read, setup, or keep-alive verb.
	if total == len(buf) && len(buf) >= 8 && buf[0] == '*' && isRESPAllReadCommands(buf) {
		return true
	}
	trimmed := bytes.TrimSpace(trimIncompleteUTF8Tail(buf, total))
	if len(trimmed) == 0 || !utf8.Valid(trimmed) {
		return false
	}
	// Bare text PING keep-alive (e.g. NATS "PING\r\n") with no arguments.
	if bytes.EqualFold(trimmed, []byte("PING")) {
		return true
	}
	isReadVerb := func(v string, allowTextAuth bool) bool {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "get", "gets", "gat", "gats", "mget", "mg", "hget", "hgetall", "hmget",
			"lrange", "lindex", "llen", "smembers", "sismember", "scard",
			"zrange", "zscore", "zcard", "exists", "ttl", "pttl",
			"select", "show", "describe", "desc", "explain",
			"fetch", "read", "lookup", "find", "search", "query", "poll",
			"list", "head", "count", "stats", "version",
			"helo", "ehlo", "noop", "quit", "connect", "info":
			return true
		case "auth":
			return allowTextAuth
		}
		return false
	}
	hasLockingSelectClause := func(full string) bool {
		upper := strings.ToUpper(full)
		return strings.Contains(upper, "FOR UPDATE") ||
			strings.Contains(upper, "SKIP LOCKED") ||
			strings.Contains(upper, "FOR SHARE") ||
			strings.Contains(upper, "FOR NO KEY UPDATE") ||
			strings.Contains(upper, "FOR KEY SHARE") ||
			strings.Contains(upper, "LOCK IN SHARE MODE") ||
			strings.Contains(upper, "UPDLOCK") ||
			strings.Contains(upper, "READPAST")
	}
	// Scan the entire reqBuff (not just the leading 64 KiB) with a 32-byte
	// chunk-boundary overlap so a locking clause at the end of a >64 KiB
	// SELECT or JSON query is never missed.
	hasLockingSelectClauseAll := func() bool {
		if hasLockingSelectClause(string(trimmed)) {
			return true
		}
		if total <= len(buf) {
			return false
		}
		var prevTail []byte
		for _, ch := range reqBuff {
			if len(ch) == 0 {
				continue
			}
			var window []byte
			if len(prevTail) > 0 {
				window = make([]byte, 0, len(prevTail)+len(ch))
				window = append(window, prevTail...)
				window = append(window, ch...)
			} else {
				window = ch
			}
			if hasLockingSelectClause(string(window)) {
				return true
			}
			if len(ch) >= 32 {
				prevTail = ch[len(ch)-32:]
			} else if len(window) >= 32 {
				prevTail = append(prevTail[:0], window[len(window)-32:]...)
			} else {
				prevTail = append(prevTail[:0], window...)
			}
		}
		return false
	}
	if trimmed[0] == '{' {
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) != nil {
			if total > len(buf) {
				if lead, ok := parseLeadingJSONScalars(trimmed); ok {
					obj = lead
				}
			}
		}
		if obj != nil {
			for _, k := range []string{"op", "operation", "action", "method", "cmd", "command", "type", "query"} {
				if raw, ok := obj[k]; ok {
					if s, ok := raw.(string); ok {
						if isReadVerb(s, false) {
							return !hasLockingSelectClauseAll()
						}
						if fields := strings.Fields(s); len(fields) > 0 && isReadVerb(fields[0], false) {
							return !hasLockingSelectClause(s) && !hasLockingSelectClauseAll()
						}
						return false
					}
				}
			}
		}
		return false
	}
	line := stripLeadingSQLComments(string(trimmed))
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = line[:nl]
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false
	}
	if !isReadVerb(fields[0], true) {
		return false
	}
	if strings.EqualFold(fields[0], "select") && hasLockingSelectClauseAll() {
		return false
	}
	return true
}

// extraCall tells, for an exchange no mock answered under exact serving (the
// proven switch), whether it is one exchange more than the open test
// recorded: one its own mocks already answered, matched as exact serving
// matches the pool (fuzzyMatch): exactly. An exchange merely like one the
// test answered is a changed exchange, not one more. It returns how many
// times the test recorded that exchange, 0 when it is not one or exact
// serving is off, and -1 when the exchange's view moved (answeredExchanges):
// its miss and the test's answered list may be of two views, so it is told
// neither one exchange more than recorded nor not one, which would name an
// exchange made elsewhere for it; it misses plainly.
func extraCall(reqBuffs [][]byte, mockDb integrations.MockMemDb) int {
	answered, oneView := answeredExchanges(mockDb)
	if !oneView {
		return -1
	}
	if len(answered) == 0 {
		return 0
	}
	idx := findExactMatch(answered, reqBuffs, true)
	if idx == -1 {
		return 0
	}
	n := 0
	for _, mk := range answered {
		if sameRequests(mk.Spec.GenericRequests, answered[idx].Spec.GenericRequests) {
			n++
		}
	}
	return max(n, 1)
}

// answeredExchanges are, under exact serving (the proven switch), the open
// test's Generic mocks that have answered, in the order they did: in no read
// any more, each answers once. None when exact serving is off. oneView is
// false, and they are none, when the exchange's view moved
// (integrations.ConsumedInCallView): they may be of another view than its
// miss.
func answeredExchanges(mockDb integrations.MockMemDb) (answered []*models.Mock, oneView bool) {
	consumed, oneView := integrations.ConsumedInCallView(mockDb)
	for _, mk := range consumed {
		if mk.Kind == models.GENERIC {
			answered = append(answered, mk)
		}
	}
	return answered, oneView
}

// sameRequests reports whether two recorded exchanges sent the same bytes.
func sameRequests(a, b []models.Payload) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i].Message) != len(b[i].Message) {
			return false
		}
		for j := range a[i].Message {
			if a[i].Message[j] != b[i].Message[j] {
				return false
			}
		}
	}
	return true
}

// buildGenericMismatchReport builds the universal mock-miss report for the
// generic (opaque TCP) parser. Field-level diffs are impossible for unparsed
// wire bytes, so the report carries the closest candidate by Jaccard
// similarity with its score — enough for the user to tell "nothing remotely
// similar was recorded" (re-record) apart from "a near-miss exists"
// (protocol drift, likely needs re-record of just this dependency).
//
// answered are, under exact serving, the open test's exchanges that already
// answered (answeredExchanges), which no read shows any more: compared after
// the pool's, so a test's changed exchange is still told how close it is to
// the one it recorded. They are only compared, never served. The caller
// passes none for an extra call.
func buildGenericMismatchReport(ctx context.Context, reqBuffs [][]byte, mockDb integrations.MockMemDb, answered []*models.Mock) *models.MockMismatchReport {
	return buildGenericMismatchReportWithMode(ctx, reqBuffs, mockDb, answered, resolveGenericCallMode(mockDb))
}

func buildGenericMismatchReportWithMode(ctx context.Context, reqBuffs [][]byte, mockDb integrations.MockMemDb, answered []*models.Mock, mode genericCallMode) *models.MockMismatchReport {
	return buildGenericMismatchReportCached(ctx, reqBuffs, mockDb, answered, mode)
}

// findBinaryMatch returns the index of the recording most like the request,
// over mxSim, or -1. The request's bytes are compared with the recording's
// (bytesSimilarity), wherever reads cut either: a read returns what has
// arrived, the recorder's as this replay's, so the same request comes in
// other pieces when it arrives at another pace or the parser is held, and
// it is still the same bytes. A recording with a noisy (obfuscated) piece
// is also compared piece by piece, that piece skipped, when the request's
// pieces line up with its own (pieceSimilarity), as it was before: only
// there are the live bytes in the redacted piece's place known. The closer
// of the two is its similarity.
func findBinaryMatch(tcsMocks []*models.Mock, reqBuffs [][]byte, mxSim float64) int {
	mxIdx := -1
	req := newSentRequest(reqBuffs)
	scratchPtr := genericStreamScratchPool.Get().(*[]byte)
	defer genericStreamScratchPool.Put(scratchPtr)
	scratch := *scratchPtr
	var old [][][]byte
	useDedup := !outsideRuleABypassFastPathForTest.Load() && len(tcsMocks) >= 8
	var seenSim map[genericReqPayloadSig]struct{}
	if useDedup {
		seenSim = make(map[genericReqPayloadSig]struct{}, 16)
	}
	for idx, mock := range tcsMocks {
		var sig genericReqPayloadSig
		var hasSig bool
		if useDedup {
			sig, hasSig = genericSingleReqSig(mock)
			if hasSig {
				if _, seen := seenSim[sig]; seen {
					// Since mxSim only increases monotonically, an identical
					// non-noisy request payload already evaluated earlier can
					// never strictly exceed mxSim.
					continue
				}
			}
		}
		recorded := mock.Spec.GenericRequests
		nc := util.NewNoiseChecker(mock.Noise)
		sim, noisy := bytesSimilarityWithThreshold(recorded, nc, req, mxSim, scratch)
		if noisy {
			if pieces := similarPieceSpans(recorded, reqBuffs, &old); pieces != nil {
				if s := pieceSimilaritySpans(recorded, nc, pieces, scratch); s > sim {
					sim = s
				}
			}
		}
		if hasSig {
			seenSim[sig] = struct{}{}
		}
		if sim > mxSim {
			mxSim = sim
			mxIdx = idx
		}
	}
	return mxIdx
}

// bytesSimilarity is the similarity of the request's bytes with recorded's
// joined, its noisy (obfuscated) pieces left out: 0 when every piece is
// noisy, as no bytes are like any. noisy reports whether a piece is noisy.
// A recording a piece of which holds no message is compared with nothing:
// 0, and not noisy, so it is not compared piece by piece either.
func bytesSimilarity(recorded []models.Payload, nc *util.NoiseChecker, req *sentRequest) (sim float64, noisy bool) {
	scratchPtr := genericStreamScratchPool.Get().(*[]byte)
	defer genericStreamScratchPool.Put(scratchPtr)
	return bytesSimilarityWithThreshold(recorded, nc, req, 0, *scratchPtr)
}

func bytesSimilarityWithThreshold(recorded []models.Payload, nc *util.NoiseChecker, req *sentRequest, minSim float64, scratch []byte) (sim float64, noisy bool) {
	recLen, recStream, noisy, ok := base64PiecesStream(recorded, nc, scratch)
	if !ok {
		return 0, false
	}
	if recLen == 0 {
		return 0, noisy
	}
	return exactJaccardStreams(recLen, recStream, req.total, chunksByteStream(req.pieces), minSim), noisy
}

// pieceSimilaritySpans is the average similarity of each piece span with the
// recorded piece at its index, a noisy (obfuscated) recorded piece skipped,
// streaming chunks without bytes.Join allocation. Every piece noisy, it is
// neutral (1.0), so the mock remains matchable: schema/length already matched.
func pieceSimilaritySpans(recorded []models.Payload, nc *util.NoiseChecker, pieces [][][]byte, scratch []byte) float64 {
	var simSum float64
	var simCount int
	for requestIndex, reqSpan := range pieces {
		mockData := recorded[requestIndex].Message[0].Data

		// Skip noisy (obfuscated) buffers — don't let them influence similarity
		if nc.IsNoisy(mockData) {
			continue
		}

		recLen, ok := base64PieceValidAndLen(mockData, scratch)
		if !ok {
			recLen = 0
		}
		recStream := func(emit func([]byte) bool) {
			if recLen > 0 {
				streamBase64String(mockData, scratch, emit)
			}
		}
		similarity := exactJaccardStreams(recLen, recStream, totalBytes(reqSpan), chunksByteStream(reqSpan), 0)
		simSum += similarity
		simCount++
	}
	if simCount == 0 {
		// All buffers were noisy — neutral match
		return 1.0
	}
	return simSum / float64(simCount)
}

func fuzzyCheck(encoded, reqBuf []byte) float64 {
	return exactJaccardStreams(
		len(encoded),
		chunksByteStream([][]byte{encoded}),
		len(reqBuf),
		chunksByteStream([][]byte{reqBuf}),
		0,
	)
}

// findExactMatch returns the index of the first mock whose recorded request
// is reqBuffs' bytes, or -1. The pieces a recording holds need not be the
// pieces this replay read: a read returns what has arrived, at most
// pUtil.ReadChunkSize, and the old read loop joined what arrived together
// into one piece (a 40 KiB request recorded whole is read here as 32 KiB and
// 8 KiB). So a mock whose pieces are not reqBuffs' is compared with
// reqBuffs' bytes cut where its own pieces end (cutLikeRecorded).
//
// Without exact serving a recorded piece that matches the mock's Noise is
// skipped, so any live piece matches it. Under exact matching, every piece
// that is not masked is compared byte for byte; a masked recorded piece
// (listed in mock.Noise) is accepted when the live piece has the same byte
// length and character-class/separator shape. Literal byte-for-byte matches
// always take priority over masked matches, and among multiple masked fits
// the first unused recording in recorded order answers.
// findLiteralExactMatch returns the index of the first mock whose recorded
// request matches reqBuffs byte for byte literally (never running Pass 2
// masked matching). Used for next-test ahead recordings outside a test so a
// non-exact background call can never steal an ahead recording via mock.Noise.
func findLiteralExactMatch(tcsMocks []*models.Mock, reqBuffs [][]byte) int {
	req := newSentRequest(reqBuffs)
	for idx, mock := range tcsMocks {
		if req.isRecorded(mock.Spec.GenericRequests, nil, true) {
			return idx
		}
	}
	return -1
}

func findExactMatch(tcsMocks []*models.Mock, reqBuffs [][]byte, exact bool) int {
	idx, _ := findExactMatchOutcome(tcsMocks, reqBuffs, exact)
	return idx
}

func findExactMatchOutcome(tcsMocks []*models.Mock, reqBuffs [][]byte, exact bool) (int, bool) {
	req := newSentRequest(reqBuffs)
	if !exact {
		for idx, mock := range tcsMocks {
			nc := util.NewNoiseChecker(mock.Noise)
			if req.isRecorded(mock.Spec.GenericRequests, nc, false) {
				return idx, false
			}
		}
		return -1, false
	}

	// Pass 1: literal byte-for-byte match across all pieces.
	hasNoise := false
	for idx, mock := range tcsMocks {
		if genericMockHasRequestMask(mock) && len(mock.Noise) > 0 {
			hasNoise = true
		}
		if req.isRecorded(mock.Spec.GenericRequests, nil, true) {
			return idx, false
		}
	}
	if !hasNoise {
		return -1, false
	}

	// Pass 2: masked-piece match — non-masked pieces must match byte for byte,
	// masked pieces must match by length and shape. Only short-circuit here
	// when every candidate is masked (zero unmarked siblings), the live call
	// is not a structured JSON object/array, and carries no date/time
	// candidate; otherwise defer to Door (d) unified ranking.
	if reqBuffLooksLikeJSON(reqBuffs) {
		return -1, false
	}
	for _, piece := range req.pieces {
		if reqBytesContainDateCandidate(piece) {
			return -1, false
		}
	}
	maskedCandTotal := 0
	matchIdx := -1
	for idx, mock := range tcsMocks {
		if !genericMockHasRequestMask(mock) || len(mock.Noise) == 0 {
			continue
		}
		nc := util.NewNoiseChecker(mock.Noise)
		if hasWholeMaskedBinaryPiece(mock.Spec.GenericRequests, nc) {
			continue
		}
		maskedCandTotal++
		if matchIdx == -1 && req.isRecordedMasked(mock.Spec.GenericRequests, nc) {
			matchIdx = idx
		}
	}
	if matchIdx != -1 && maskedCandTotal == len(tcsMocks) {
		return matchIdx, true
	}
	return -1, false
}

// isRecorded reports whether the request is recorded's bytes, in its own
// pieces or cut where recorded's end, a noisy (obfuscated) recorded piece not
// compared where nc names it (nil: every piece compared). With exact, each
// piece is compared as bytes (isRecordedBytesChunks). Compares directly across
// chunk slices without bytes.Join or full-buffer base64 allocations.
var genericStreamScratchPool = sync.Pool{
	New: func() any {
		b := make([]byte, streamScratchSize)
		return &b
	},
}

func (r *sentRequest) isRecorded(recorded []models.Payload, nc *util.NoiseChecker, exact bool) bool {
	if len(recorded) == 0 {
		return len(r.pieces) == 0
	}
	var scratchPtr *[]byte
	var scratch, rawScratch, b64Scratch []byte
	defer func() {
		if scratchPtr != nil {
			genericStreamScratchPool.Put(scratchPtr)
		}
	}()
	ensureScratch := func() {
		if scratch == nil {
			scratchPtr = genericStreamScratchPool.Get().(*[]byte)
			scratch = *scratchPtr
		}
	}
	ensureB64Scratch := func() {
		if rawScratch == nil {
			rawScratch = make([]byte, 24<<10) // 3 * 8192 bytes -> 32 KiB base64
			b64Scratch = make([]byte, 32<<10)
		}
	}

	if len(recorded) == len(r.pieces) {
		ok := true
		singleB64 := ""
		if len(r.pieces) == 1 {
			singleB64 = r.singleBase64()
		}
		for i, piece := range r.pieces {
			b64Fast := ""
			if len(r.pieces) == 1 {
				b64Fast = singleB64
			}
			if !samePieceChunksFast(recorded[i], [][]byte{piece}, nc, exact, b64Fast, ensureScratch, &scratch, ensureB64Scratch, &rawScratch, &b64Scratch) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}

	sum, aligned := 0, len(recorded) == len(r.pieces)
	for i, p := range recorded {
		n := recordedPieceLen(p)
		if n < 0 {
			return false
		}
		sum += n
		aligned = aligned && n == len(r.pieces[i])
	}
	if aligned || sum != r.total {
		return false
	}

	// Walk a zero-copy cursor over r.pieces, slicing each recorded piece's
	// span without joining or copying the underlying bytes.
	ci, co := 0, 0
	var span [][]byte
	for _, p := range recorded {
		n := recordedPieceLen(p)
		span = span[:0]
		rem := n
		for rem > 0 {
			for ci < len(r.pieces) && co >= len(r.pieces[ci]) {
				ci++
				co = 0
			}
			if ci >= len(r.pieces) {
				return false
			}
			avail := r.pieces[ci][co:]
			take := min(rem, len(avail))
			span = append(span, avail[:take])
			rem -= take
			co += take
		}
		if !samePieceChunksFast(p, span, nc, exact, "", ensureScratch, &scratch, ensureB64Scratch, &rawScratch, &b64Scratch) {
			return false
		}
	}
	return true
}

func samePieceChunksFast(
	p models.Payload,
	chunks [][]byte,
	nc *util.NoiseChecker,
	exact bool,
	b64Fast string,
	ensureScratch func(),
	scratch *[]byte,
	ensureB64 func(),
	rawScratch, b64Scratch *[]byte,
) bool {
	if exact {
		return isRecordedBytesChunksFast(p, chunks, b64Fast, ensureScratch, scratch)
	}
	if len(p.Message) == 0 {
		return false
	}
	mockData := p.Message[0].Data
	if nc != nil && nc.IsNoisy(mockData) {
		return true
	}
	// The recorder keeps an ASCII piece as it is, any other base64 encoded
	// (encodePayload): compare in that form without allocating full copies.
	if chunksAreASCII(chunks) {
		return chunksEqualString(chunks, mockData)
	}
	if b64Fast != "" && !strings.ContainsAny(mockData, "\r\n") {
		return mockData == b64Fast
	}
	return chunksEqualBase64String(chunks, mockData, ensureB64, rawScratch, b64Scratch)
}

// isRecordedBytesChunks reports whether chunks hold the exact bytes recorded in p
// (see isRecordedBytes contract) without allocating a full decoded copy.
func isRecordedBytesChunks(p models.Payload, chunks [][]byte, ensureScratch func(), scratch *[]byte) bool {
	return isRecordedBytesChunksFast(p, chunks, "", ensureScratch, scratch)
}

func isRecordedBytesChunksFast(p models.Payload, chunks [][]byte, b64Fast string, ensureScratch func(), scratch *[]byte) bool {
	if len(p.Message) != 1 {
		return false
	}
	msg := p.Message[0]
	switch msg.Type {
	case models.String:
		return chunksEqualString(chunks, msg.Data)
	case binaryPayload:
		if !strings.ContainsAny(msg.Data, "\r\n") {
			if n := recordedPieceLen(p); n < 0 || n != totalBytes(chunks) {
				return false
			}
			if b64Fast != "" {
				return msg.Data == b64Fast
			}
		}
		ensureScratch()
		dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(msg.Data))
		buf := *scratch
		for _, ch := range chunks {
			off := 0
			for off < len(ch) {
				lim := min(len(ch)-off, len(buf))
				n, err := dec.Read(buf[:lim])
				if n > 0 {
					if !bytes.Equal(buf[:n], ch[off:off+n]) {
						return false
					}
					off += n
				}
				if err == io.EOF {
					if off < len(ch) {
						return false
					}
					break
				}
				if err != nil {
					return false
				}
			}
		}
		n, err := dec.Read(buf[:1])
		return n == 0 && err == io.EOF
	}
	return false
}

func chunksAreASCII(chunks [][]byte) bool {
	for _, c := range chunks {
		for _, b := range c {
			if b > 0x7f {
				return false
			}
		}
	}
	return true
}

func chunksEqualString(chunks [][]byte, want string) bool {
	off := 0
	for _, c := range chunks {
		if off+len(c) > len(want) {
			return false
		}
		if string(c) != want[off:off+len(c)] {
			return false
		}
		off += len(c)
	}
	return off == len(want)
}

func chunksEqualBase64String(chunks [][]byte, want string, ensureB64 func(), rawScratch, b64Scratch *[]byte) bool {
	total := totalBytes(chunks)
	if base64.StdEncoding.EncodedLen(total) != len(want) {
		return false
	}
	if total == 0 {
		return true
	}
	ensureB64()
	raw := *rawScratch
	b64 := *b64Scratch
	ci, co := 0, 0
	b64Off := 0
	for {
		filled := 0
		for filled < len(raw) && ci < len(chunks) {
			avail := chunks[ci][co:]
			if len(avail) == 0 {
				ci++
				co = 0
				continue
			}
			n := copy(raw[filled:], avail)
			filled += n
			co += n
			if co >= len(chunks[ci]) {
				ci++
				co = 0
			}
		}
		if filled == 0 {
			break
		}
		encLen := base64.StdEncoding.EncodedLen(filled)
		base64.StdEncoding.Encode(b64[:encLen], raw[:filled])
		if string(b64[:encLen]) != want[b64Off:b64Off+encLen] {
			return false
		}
		b64Off += encLen
	}
	return b64Off == len(want)
}

// sentRequest is what a connection sent for one exchange, in the pieces its
// reads returned.
type sentRequest struct {
	pieces         [][]byte
	total          int
	b64Single      string
	b64SingleReady bool
}

func (r *sentRequest) singleBase64() string {
	if r == nil || len(r.pieces) != 1 || len(r.pieces[0]) > 16<<10 {
		return ""
	}
	if !r.b64SingleReady {
		r.b64Single = base64.StdEncoding.EncodeToString(r.pieces[0])
		r.b64SingleReady = true
	}
	return r.b64Single
}

func newSentRequest(pieces [][]byte) *sentRequest {
	r := &sentRequest{pieces: pieces}
	for _, p := range pieces {
		r.total += len(p)
	}
	return r
}

// recordedPieceLen is how many bytes a recorded request piece holds: its
// data's length for a piece kept as text (models.String), the length its
// base64 decodes to for any other (encodePayload; the replay decodes a
// response piece the same way). -1 when that data is not base64 of a whole
// number of bytes, or the piece holds no message. A piece holding more than
// one message is cut at its first's length, as before: under exact serving
// the piece cut there is then refused (isRecordedBytesChunks), and with the
// switch off it is compared with that first message, so switch-off is unchanged.
func recordedPieceLen(p models.Payload) int {
	if len(p.Message) == 0 {
		return -1
	}
	msg := p.Message[0]
	if msg.Type == models.String {
		return len(msg.Data)
	}
	d := msg.Data
	if len(d)%4 != 0 {
		return -1
	}
	n := len(d) / 4 * 3
	switch {
	case strings.HasSuffix(d, "=="):
		n -= 2
	case strings.HasSuffix(d, "="):
		n--
	}
	return n
}

// similarPieceSpans returns reqBuffs grouped into piece spans matching
// recorded's count without bytes.Join: either one span per read chunk, or
// grouped as the old read loop coalesced full ReadChunkSize reads.
func similarPieceSpans(recorded []models.Payload, reqBuffs [][]byte, old *[][][]byte) [][][]byte {
	if len(recorded) == len(reqBuffs) {
		out := make([][][]byte, len(reqBuffs))
		for i := range reqBuffs {
			out[i] = reqBuffs[i : i+1]
		}
		return out
	}
	if *old == nil {
		*old = coalescedSpansLikeOldReads(reqBuffs)
	}
	if len(recorded) == len(*old) {
		return *old
	}
	return nil
}

// coalescedSpansLikeOldReads groups pieces as the old read loop coalesced
// contiguous full ReadChunkSize reads, returning slice views with zero bytes.Join.
func coalescedSpansLikeOldReads(pieces [][]byte) [][][]byte {
	out := make([][][]byte, 0, len(pieces))
	for i := 0; i < len(pieces); {
		j := i
		for j < len(pieces)-1 && len(pieces[j]) == pUtil.ReadChunkSize {
			j++
		}
		out = append(out, pieces[i:j+1])
		i = j + 1
	}
	return out
}
