package replay

import (
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestWindowOwnershipAndNoteAhead_OmitFormattedTimestampsParity(t *testing.T) {
	base := time.Date(2026, 12, 28, 5, 0, 0, 250000000, time.UTC)
	cases := []*models.TestCase{
		{
			Name: "test-1",
			Kind: models.HTTP,
			HTTPReq: models.HTTPReq{
				Timestamp: base.Add(10 * time.Second),
			},
			HTTPResp: models.HTTPResp{
				Timestamp: base.Add(20 * time.Second),
			},
		},
		{
			Name: "test-2",
			Kind: models.HTTP,
			HTTPReq: models.HTTPReq{
				Timestamp: base.Add(30 * time.Second),
			},
			HTTPResp: models.HTTPResp{
				Timestamp: base.Add(40 * time.Second),
			},
		},
	}

	// Register an in-flight mock (sent before test-1 start, answered inside test-1)
	// plus an in-test mock, a gap worker mock, and a post-last-test AtStop worker mock.
	inFlight := &models.Mock{
		Name: "m-inflight",
		Kind: models.KAFKA,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(8 * time.Second),
			ResTimestampMock: base.Add(12 * time.Second),
		},
	}
	inTest := &models.Mock{
		Name: "m-t1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(14 * time.Second),
			ResTimestampMock: base.Add(14*time.Second + 2*time.Millisecond),
		},
	}
	gapWorker := &models.Mock{
		Name: "m-gap",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(25 * time.Second),
			ResTimestampMock: base.Add(25*time.Second + 1*time.Millisecond),
		},
	}
	postWorker := &models.Mock{
		Name: "m-post",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(50 * time.Second),
			ResTimestampMock: base.Add(50*time.Second + 1*time.Millisecond),
		},
	}
	stored := []*models.Mock{inFlight, inTest, gapWorker, postWorker}

	r := &Replayer{logger: zap.NewNop()}
	slimMap, slimWorker, _ := r.windowOwnershipOf("test-set-0", cases, "test", nil, stored)

	// Verify slim entries omitted RFC3339 strings
	for tcID, list := range slimMap {
		for _, e := range list {
			if e.ReqTimestampMock != "" || e.ResTimestampMock != "" {
				t.Fatalf("expected omitted timestamps in slimMap[%s]: %+v", tcID, e)
			}
		}
	}
	for _, e := range slimWorker {
		if e.ReqTimestampMock != "" || e.ResTimestampMock != "" {
			t.Fatalf("expected omitted timestamps in slimWorker: %+v", e)
		}
	}

	// Compare against full DeriveWindowMappings + MarkAtStop + noteAhead
	wins := []models.TestWindow{models.RecordedWindow(cases[0]), models.RecordedWindow(cases[1])}
	wm := make([]models.WindowedMock, 0, len(stored))
	placed := make(map[string]time.Time, len(stored))
	for _, m := range stored {
		w := models.NewWindowedMock(m)
		wm = append(wm, w)
		placed[w.Name] = w.Place
	}
	fullDerived := models.DeriveWindowMappings(wins, wm)
	models.MarkAtStop(fullDerived.Worker, placed, models.LastWindowEnd(wins))
	fullMap := make(map[string][]models.MockEntry, len(fullDerived.Tests))
	for _, tc := range fullDerived.Tests {
		fullMap[tc.ID] = tc.Mocks
	}

	// AtStop parity on worker mocks
	if len(slimWorker) != len(fullDerived.Worker) {
		t.Fatalf("worker len mismatch: slim=%d full=%d", len(slimWorker), len(fullDerived.Worker))
	}
	for i := range slimWorker {
		if slimWorker[i].Name != fullDerived.Worker[i].Name ||
			slimWorker[i].Place != fullDerived.Worker[i].Place ||
			slimWorker[i].AtStop != fullDerived.Worker[i].AtStop {
			t.Fatalf("worker[%d] mismatch: slim=%+v full=%+v", i, slimWorker[i], fullDerived.Worker[i])
		}
	}
	// Verify postWorker IS marked AtStop and gapWorker is NOT
	var sawGap, sawPost bool
	for _, e := range slimWorker {
		if e.Name == "m-gap" {
			sawGap = true
			if e.AtStop {
				t.Fatalf("m-gap should not be AtStop")
			}
		}
		if e.Name == "m-post" {
			sawPost = true
			if !e.AtStop {
				t.Fatalf("m-post should be AtStop")
			}
		}
	}
	if !sawGap || !sawPost {
		t.Fatalf("missing expected worker mocks: sawGap=%v sawPost=%v", sawGap, sawPost)
	}

	// noteAhead parity when called with stored mocks on slimMap vs fullMap
	fullPlan := newExactPlan(fullMap, fullDerived.Worker, stored)
	fullPlan.noteAhead(fullMap, cases)
	slimPlan := newExactPlan(slimMap, slimWorker, stored)
	slimPlan.noteAhead(slimMap, cases, stored)

	if !reflect.DeepEqual(fullPlan.ahead, slimPlan.ahead) {
		t.Fatalf("noteAhead mismatch:\nfull=%+v\nslim=%+v", fullPlan.ahead, slimPlan.ahead)
	}
}
