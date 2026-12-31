package generic

import (
	"bytes"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// genericMayServeGateCalls counts non-byte-equal candidates evaluated by
// genericFinalMayServe so door tests can assert at runtime that every
// non-byte-equal serve/confirm door traverses the single final Rule 5 gate.
var genericMayServeGateCalls atomic.Int64

// ResetGenericMayServeGateCallsForTest resets the final MayServe gate call
// counter for tests.
func ResetGenericMayServeGateCallsForTest() {
	genericMayServeGateCalls.Store(0)
}

// GenericMayServeGateCallsForTest returns the number of non-byte-equal
// candidate checks that passed through genericFinalMayServe since the last
// reset.
func GenericMayServeGateCallsForTest() int64 {
	return genericMayServeGateCalls.Load()
}

// genericIsByteEqualRequest reports whether reqBuff is byte-for-byte equal to
// cand's recorded request (including MS-TDS packets whose only difference is
// the 2-byte status/packet-id header). Byte-equal calls bypass MayServe.
func genericIsByteEqualRequest(cand *models.Mock, reqBuff [][]byte) bool {
	if cand == nil || len(reqBuff) == 0 || len(cand.Spec.GenericRequests) == 0 {
		return false
	}
	sentReq := newSentRequest(reqBuff)
	if sentReq.isRecorded(cand.Spec.GenericRequests, nil, true) {
		return true
	}
	if total := totalBytes(reqBuff); total >= 16 && total <= maxGenericDynamicValBytes {
		liveRaw := joinChunksBounded(reqBuff, total)
		if recRaw, ok := mockRecordedRawBounded(cand); ok && genericExactOutsideBytesMatch(recRaw, liveRaw) {
			return true
		}
	}
	return false
}

// genericFinalMayServe is the single final Rule 5 choke-point before serving
// or confirming any non-byte-equal Generic or SQL Server candidate.
//
// It is strictly read-only and never consumes cand. When it returns false, the
// caller must skip cand (without marking it consumed or gone in shared
// snapshots), try the next candidate, and refuse only when none remains.
func genericFinalMayServe(
	mockDb integrations.MockMemDb,
	cand *models.Mock,
	reqBuff [][]byte,
	extraSetMocks []*models.Mock,
) bool {
	if cand == nil || len(reqBuff) == 0 {
		return true
	}
	if mockDb != nil && integrations.IsOutsideTest(mockDb) && genericBeforeFirstTest(mockDb) {
		return true
	}
	if genericIsByteEqualRequest(cand, reqBuff) {
		return true
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > maxGenericDynamicValBytes {
		return true
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	liveEntries := extractGenericClearEntries(liveRaw)
	if len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03) && hasPayloadHook() {
		if hookRaw, okHook := applyGenericPayloadHook(liveRaw); okHook && !bytes.Equal(hookRaw, liveRaw) {
			if hookEntries := extractGenericClearEntries(hookRaw); len(hookEntries) > 0 {
				liveEntries = hookEntries
			}
		}
	}
	if len(liveEntries) == 0 {
		return true
	}
	genericMayServeGateCalls.Add(1)
	checkDB := mockDb
	if mockDb != nil && !integrations.IsOutsideTest(mockDb) {
		if _, alreadyWrapped := mockDb.(interface{ hasGenericSessionOwnWrapper() }); !alreadyWrapped {
			if sessionInWin, inWin := openTestSessionMocksForMaskedFallback(mockDb); len(sessionInWin) > 0 && inWin != nil {
				sessionOwn := make(map[*models.Mock]struct{}, len(sessionInWin))
				for _, sm := range sessionInWin {
					if sm != nil && inWin(sm) {
						sessionOwn[sm] = struct{}{}
					}
				}
				if len(sessionOwn) > 0 {
					checkDB = wrapGenericOpenTestWindowOwnDB(mockDb, sessionOwn)
				}
			}
		}
	}
	var shapeMocks []*models.Mock
	if !genericHasRecordedSetRanger(checkDB) {
		shapeMocks = extraSetMocks
	}
	cfg := integrations.MayServeConfig{
		DB:               checkDB,
		Kind:             models.GENERIC,
		ShapeMocks:       shapeMocks,
		Extract:          genericMemoizedClearEntriesExtractor(checkDB),
		BareReceiptWrite: isGenericOutsideWriteRequest(checkDB, reqBuff) && genericMockIsBareReceipt(cand),
	}
	return integrations.MayServe(cfg, cand, liveEntries)
}
