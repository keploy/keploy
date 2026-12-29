package generic

import (
	"context"
	"encoding/base64"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func TestGeneric_OutsideRuleA_DateRankDedupAndNonDateGate_ClockDayMoved(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(7 * 24 * time.Hour) // ClockDayMoved == true

	if !dynamicval.ClockDayMoved(recAt, liveNow) {
		t.Fatalf("expected ClockDayMoved(recAt, liveNow) == true")
	}

	// 1. Non-date traffic must NOT trigger date-candidate gating.
	nonDateLive := []byte("SELECT value FROM own WHERE id = 1600001\r\n")
	if reqBytesContainDateCandidate(nonDateLive) {
		t.Fatalf("reqBytesContainDateCandidate(%q) = true, want false", nonDateLive)
	}

	// 2. English month-name extra date forms MUST trigger date-candidate gating.
	for _, sample := range []string{
		"REPORT FROM Dec 23, 2026 STATUS OK\r\n",
		"REPORT FROM December 23, 2026 STATUS OK\r\n",
		"REPORT FROM 23 Dec 2026 STATUS OK\r\n",
		"REPORT FROM 2026-12-23 STATUS OK\r\n",
	} {
		if !reqBytesContainDateCandidate([]byte(sample)) {
			t.Fatalf("reqBytesContainDateCandidate(%q) = false, want true", sample)
		}
	}

	// 3. 6,000 identical mocks with ClockDayMoved == true: when the first
	//    candidate evaluates to rank 0 (DateZoneRankKnownZone), findBinaryMatchFilteredWithHit
	//    must NOT re-invoke dateRankFn on the remaining 5,999 duplicates.
	const nCopies = 6000
	recPayload := []byte("REPORT FROM 2026-12-20 STATUS OK\r\n")
	livePayload := []byte("REPORT FROM 2026-12-27 STATUS OK\r\n")
	encRec := base64.StdEncoding.EncodeToString(recPayload)
	encResp := base64.StdEncoding.EncodeToString([]byte("ANS OK\r\n"))

	mocks := make([]*models.Mock, nCopies)
	for i := 0; i < nCopies; i++ {
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("dup-date-%04d", i),
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin: models.FromClient,
					Message: []models.OutputBinary{{
						Type: "binary",
						Data: encRec,
					}},
				}},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "binary",
						Data: encResp,
					}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				ID:         i + 1,
				IsFiltered: true,
			},
		}
	}

	baseOpts := dynamicval.Options{
		Now: liveNow,
	}
	var rankCalls atomic.Int32
	dateRankFn := func(m *models.Mock) uint8 {
		rankCalls.Add(1)
		return genericOutsideDateZoneRank(ctx, m, livePayload, baseOpts)
	}

	idx := findBinaryMatchFilteredWithHit(
		mocks,
		[][]byte{livePayload},
		livePayload,
		0.4,
		func(*models.Mock) bool { return true },
		nil,
		nil,
		dateRankFn,
	)
	if idx != 0 {
		t.Fatalf("findBinaryMatchFilteredWithHit = %d, want 0", idx)
	}
	if got := rankCalls.Load(); got != 1 {
		t.Fatalf("dateRankFn called %d times across %d identical rank-0 mocks; want 1", got, nCopies)
	}

	// 4. Non-date 6,000 identical mocks with ClockDayMoved == true and nil
	//    dateRankFn (as wired by reqBytesContainDateCandidate gate) must
	//    match cleanly with zero date-rank work.
	encNonDate := base64.StdEncoding.EncodeToString([]byte("SELECT value FROM own WHERE id = 1600002\r\n"))
	ndMocks := make([]*models.Mock, nCopies)
	for i := 0; i < nCopies; i++ {
		ndMocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("dup-nondate-%04d", i),
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin: models.FromClient,
					Message: []models.OutputBinary{{
						Type: "binary",
						Data: encNonDate,
					}},
				}},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "binary",
						Data: encResp,
					}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				ID:         i + 1,
				IsFiltered: true,
			},
		}
	}
	t0 := time.Now()
	ndIdx := findBinaryMatchFilteredWithHit(
		ndMocks,
		[][]byte{nonDateLive},
		nonDateLive,
		0.4,
		func(*models.Mock) bool { return true },
		nil,
		nil,
		nil,
	)
	if ndIdx != 0 {
		t.Fatalf("non-date findBinaryMatchFilteredWithHit = %d, want 0", ndIdx)
	}
	t.Logf("non-date 6000 identical mocks with ClockDayMoved=true matched idx=0 in %s", time.Since(t0))
}
