package learn

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// RawOf reads a held mock's Spec as it is: without its held answer. Its
// text is therefore not all of its payload, so it keeps no ID — the ID is
// only claimed where the full recording was read (inline, hydrated, or
// through the set's lazy load).
func TestRawOfDoesNotIDAnUnhydratedHeldMock(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	newMock := func(held bool) *models.Mock {
		m := &models.Mock{
			Name: "held-mock",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api/items"},
			},
		}
		m.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
			return &models.HTTPResp{StatusCode: 200, Body: "ok"}, nil, nil
		})
		if held {
			m.MarkResponseHeld()
		}
		return m
	}

	if got := RawOf(newMock(false), true); got.id != "" {
		t.Fatalf("plain spilled mock Raw id = %q, want empty", got.id)
	}
	held := newMock(true)
	if got := RawOf(held, true); got.id != "" {
		t.Fatalf("unhydrated held mock Raw id = %q, want empty (its text lacks the held answer)", got.id)
	}
}

// With a set that keeps payloads, ReadRaw of a held mock takes the set's
// lazy path (answer read back by withAnswer, once per set), not the per-test
// parked read.
func TestReadRawOfAHeldMockUsesTheSetCache(t *testing.T) {
	defer func(b int64) { bodyBudget = b }(bodyBudget)
	defer func() { everyCacheSet = false }()
	bodyBudget = 64 << 20
	everyCacheSet = true

	at := time.Unix(1_700_000_000, 0).UTC()
	m := &models.Mock{
		Name: "held-mock",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api/items"},
		},
	}
	m.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return &models.HTTPResp{StatusCode: 200, Body: "held-answer-marker"}, nil, nil
	})
	m.MarkResponseHeld()

	dc := NewDriftCache()
	if dc.set == nil || !dc.set.keepsPayloads() {
		t.Fatal("precondition: set does not keep payloads")
	}
	raw, err := dc.ReadRaw(m, true)
	if err != nil {
		t.Fatalf("ReadRaw(held): %v", err)
	}
	if !strings.Contains(raw.Text(), "held-answer-marker") {
		t.Fatalf("held mock payload lacks its answer: %q", raw.Text())
	}
	if raw.id != MockID(m) {
		t.Fatalf("held mock Raw id = %q, want MockID %q (lazy load reads the whole recording)", raw.id, MockID(m))
	}
	if raw.id != MockID(m) {
		t.Fatalf("held mock Raw id = %q, want MockID %q", raw.id, MockID(m))
	}
}
