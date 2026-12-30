package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type gap827AllSetStore struct {
	*mayServeTestStore
}

func (s *gap827AllSetStore) ExactMatchingArmed() bool { return true }

func (s *gap827AllSetStore) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, m := range s.allMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

// TestMayServe_Gap827_AppMintedID_SentBeforeLaterEchoServed_ReverseRefused
// verifies Rule 5 Step 1 origin time-ordering:
//   - Send at t=0 with 19-digit app-minted ID followed by a later HTTP response
//     at t+1s echoing that ID -> MayServe MUST allow (true).
//   - Reverse (HTTP response at t=0 returning the ID, send at t+1s using it)
//     -> MayServe MUST refuse (false).
func TestMayServe_Gap827_AppMintedID_SentBeforeLaterEchoServed_ReverseRefused(t *testing.T) {
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	extractID := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		if v := m.Spec.Metadata["kv:body.id"]; v != "" {
			return []ClearIDEntry{{Field: "body.id", Value: v}}
		}
		return nil
	}

	makePair := func(sendFirst bool) (*models.Mock, *gap827AllSetStore) {
		var sendTS, respTS time.Time
		if sendFirst {
			sendTS = base
			respTS = base.Add(time.Second)
		} else {
			respTS = base
			sendTS = base.Add(time.Second)
		}
		sendMock := makeMayServeMock("send-19d", sendTS, map[string]string{
			"body.id": "1234567890123456789",
		}, nil, nil)
		echoMock := &models.Mock{
			Kind: models.HTTP,
			Name: "http-echo-19d",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://svc/jobs",
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"jobs":[{"id":1234567890123456789}]}`,
				},
				ReqTimestampMock: respTS,
				ResTimestampMock: respTS.Add(10 * time.Millisecond),
			},
		}
		all := []*models.Mock{sendMock, echoMock}
		own := []*models.Mock{sendMock, echoMock}
		st := &gap827AllSetStore{mayServeTestStore: newMayServeTestStore(82701, all, own, base.Add(-time.Second), base.Add(10*time.Second), nil)}
		return sendMock, st
	}

	live := []ClearIDEntry{{Field: "body.id", Value: "9876543210987654321"}}

	t.Run("send_then_later_echo_served", func(t *testing.T) {
		sendMock, st := makePair(true)
		cfg := MayServeConfig{
			DB:      st,
			Kind:    models.HTTP,
			Extract: extractID,
		}
		if !MayServe(cfg, sendMock, live) {
			t.Fatalf("gap :827: app-minted 19-digit ID sent at t=0 before t+1s echo MUST be allowed by MayServe")
		}
	})

	t.Run("earlier_answer_then_send_refused", func(t *testing.T) {
		sendMock, st := makePair(false)
		cfg := MayServeConfig{
			DB:      st,
			Kind:    models.HTTP,
			Extract: extractID,
		}
		if MayServe(cfg, sendMock, live) {
			t.Fatalf("gap :827 reverse: 19-digit ID answered at t=0 before t+1s send MUST be refused by MayServe")
		}
	})
}

// TestLearnedMarkPrecedence_Gap1543_MeasuredFieldWithLearnedMarkNotBlockedByRule2
// verifies that a learned mark on a KindMeasured field (elapsed_ms: 2 -> 3)
// does not degrade the recording to LearnedMarkOnlyByMark behind consumed
// elapsed_ms=3, while a learned mark on a non-measured customer ID field
// (24567 -> 24568) still classifies as LearnedMarkOnlyByMark and is blocked by
// consumed 24568 under Rule 2.
func TestLearnedMarkPrecedence_Gap1543_MeasuredFieldWithLearnedMarkNotBlockedByRule2(t *testing.T) {
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	t.Run("measured_elapsed_ms_with_learned_mark_not_blocked", func(t *testing.T) {
		extract := func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			return []ClearIDEntry{
				{Field: "body.event", Value: "payment.done"},
				{Field: "body.elapsed_ms", Value: m.Spec.Metadata["kv:body.elapsed_ms"]},
			}
		}
		m2 := makeMayServeMock("own-ms-2", base.Add(10*time.Millisecond), map[string]string{"body.elapsed_ms": "2"}, nil, nil)
		m2.Spec.ReqBodyNoise = map[string][]string{"body.elapsed_ms": {}}
		m3 := makeMayServeMock("own-ms-3", base.Add(20*time.Millisecond), map[string]string{"body.elapsed_ms": "3"}, nil, nil)
		m3.Spec.ReqBodyNoise = map[string][]string{"body.elapsed_ms": {}}

		all := []*models.Mock{m2, m3}
		st := newMayServeTestStore(15431, all, all, base, base.Add(10*time.Second), nil)
		live := []ClearIDEntry{
			{Field: "body.event", Value: "payment.done"},
			{Field: "body.elapsed_ms", Value: "3"},
		}
		got := FilterByLearnedMarkPrecedenceWithRule5(
			st, live, []*models.Mock{m2}, all, nil, extract, nil, nil, nil,
		)
		if len(got) != 1 || got[0] != m2 {
			t.Fatalf("gap :1543: measured elapsed_ms (2->3) with learned mark must survive Rule 2, got %v", got)
		}
	})

	t.Run("non_measured_customer_with_learned_mark_still_blocked_by_rule2", func(t *testing.T) {
		extract := func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			return []ClearIDEntry{
				{Field: "body.event", Value: "order.created"},
				{Field: "body.customer", Value: m.Spec.Metadata["kv:body.customer"]},
			}
		}
		mA := makeMayServeMock("own-cust-A", base.Add(10*time.Millisecond), map[string]string{"body.customer": "24567"}, nil, nil)
		mA.Spec.ReqBodyNoise = map[string][]string{"body.customer": {}}
		mB := makeMayServeMock("own-cust-B", base.Add(20*time.Millisecond), map[string]string{"body.customer": "24568"}, nil, nil)
		mB.Spec.ReqBodyNoise = map[string][]string{"body.customer": {}}

		all := []*models.Mock{mA, mB}
		st := newMayServeTestStore(15432, all, all, base, base.Add(10*time.Second), nil)
		live := []ClearIDEntry{
			{Field: "body.event", Value: "order.created"},
			{Field: "body.customer", Value: "24568"},
		}
		got := FilterByLearnedMarkPrecedenceWithRule5(
			st, live, []*models.Mock{mA}, all, nil, extract, nil, nil, nil,
		)
		if len(got) != 0 {
			t.Fatalf("negative control: non-measured customer (24567->24568) with learned mark must still be blocked by consumed 24568, got %v", got)
		}
	})
}
