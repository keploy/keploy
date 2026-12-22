package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type stubBandWalkDb struct {
	integrations.MockMemDb
	staged []*models.Mock
	sv     integrations.SequenceView
}

func (s *stubBandWalkDb) SequenceView() (integrations.SequenceView, bool) { return s.sv, true }
func (s *stubBandWalkDb) StagedMocks() []*models.Mock                     { return s.staged }
func (s *stubBandWalkDb) GetFilteredMocks() ([]*models.Mock, error)       { return s.staged, nil }
func (s *stubBandWalkDb) GetUnFilteredMocks() ([]*models.Mock, error)     { return nil, nil }

type stubBandCursor struct {
	served map[string]bool
}

func (c *stubBandCursor) MockCursorIndex(key string, _ int) int {
	if c.served[key] {
		return 1
	}
	return 0
}
func (c *stubBandCursor) AdvanceMockCursor(key string, _, _ int) { c.served[key] = true }
func (c *stubBandCursor) MarkServed(name string)                 { c.served[name] = true }
func (c *stubBandCursor) IsServed(name string) bool              { return c.served[name] }
func (c *stubBandCursor) ServedIn(string, string) bool           { return false }
func (c *stubBandCursor) MarkServedIn(string, string)            {}

func TestBandWalk_BackgroundExcludesUnreachedOffers(t *testing.T) {
	m1 := &models.Mock{Name: "mock-1"}
	m2 := &models.Mock{Name: "mock-2"}
	m3 := &models.Mock{Name: "mock-3"} // future place-gated mock, not yet offered

	bgCursor := &stubBandCursor{served: map[string]bool{servedKey(m1): true, servedKey(m2): true}}
	sv := integrations.SequenceView{
		Cursor: bgCursor,
		Offers: func(m *models.Mock) bool { return m.Name == "mock-1" || m.Name == "mock-2" },
	}
	db := &stubBandWalkDb{staged: []*models.Mock{m1, m2, m3}, sv: sv}
	member := func(*models.Mock) bool { return true }

	idx, _, answered := bandWalk([]*models.Mock{m1, m2}, bgCursor, true, sv, db, member)
	if answered != nil {
		t.Fatalf("bandWalk refused saturation on poll #3 with answered=%+v; want saturation on mock-2", answered)
	}
	if idx != 1 {
		t.Fatalf("bandWalk picked index %d; want 1 (mock-2)", idx)
	}
}

func TestStatefulMember_ExcludesOpenAtStopMock(t *testing.T) {
	answered := &models.Mock{
		Name:         "mock-1",
		Kind:         models.HTTP,
		TestModeInfo: models.TestModeInfo{Consume: models.ConsumeCursorSaturate},
	}
	openAtStop := &models.Mock{
		Name: "mock-3",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Fault: &models.Fault{OpenAtStop: true},
		},
		TestModeInfo: models.TestModeInfo{Consume: models.ConsumeCursorSaturate},
	}
	fn := statefulMember(func(*models.Mock) bool { return true }, func(*models.Mock) bool { return true })
	if !fn(answered) {
		t.Fatal("expected answered ConsumeCursorSaturate mock to be included in statefulMember")
	}
	if fn(openAtStop) {
		t.Fatal("expected OpenAtStop fault mock to be excluded from statefulMember so saturation is not blocked")
	}
}
