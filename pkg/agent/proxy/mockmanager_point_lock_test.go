package proxy

import (
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// The point-update doors (UpdateUnFilteredMock, DeleteUnFilteredMock,
// DeleteFilteredMock) change a recording in the global tier and in its
// per-kind tier. A staging of the set swaps both tiers, so an update that
// reads one tier before the swap and the other after it leaves them holding
// different entries for the same recording: the per-kind fast path then
// serves something the global tier no longer has, or misses what it has.
// Each door runs beside a staging of its tier, many times, and the two tiers
// must agree after every pair.

func pointLockMock(name, body string) *models.Mock {
	at := models.BaseTime.Add(time.Millisecond)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/x"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
	}
}

// pointLockPerTestMock is a plain per-test HTTP recording, the kind the
// per-test tier holds.
func pointLockPerTestMock(name, body string) *models.Mock {
	mk := pointLockMock(name, body)
	mk.Spec.Metadata = map[string]string{"type": "mocks"}
	mk.TestModeInfo = models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true}
	return mk
}

// treeMockNamed is the live mock called name in t, by its name index or, for
// an unindexed tree, a walk.
func treeMockNamed(t *TreeDb, name string) *models.Mock {
	if t == nil {
		return nil
	}
	var out *models.Mock
	t.rangeValues(func(v interface{}) bool {
		if mk, ok := v.(*models.Mock); ok && mk != nil && mk.Name == name {
			out = mk
			return false
		}
		return true
	})
	return out
}

// mockBody names a mock by what its answer says, so two tiers' copies of the
// same recording compare equal even when they are different pointers.
func mockBody(m *models.Mock) string {
	if m == nil {
		return "<nil>"
	}
	if m.Spec.HTTPResp == nil {
		return m.Name + "/<no answer>"
	}
	return m.Name + "/" + m.Spec.HTTPResp.Body
}

// tiersAgree fails when the global tree and the per-kind tree hold different
// answers for name.
func tiersAgree(t *testing.T, round int, mm *MockManager, global, perKind func(*MockManager) *TreeDb, name string) {
	t.Helper()
	mm.treesMu.RLock()
	g, k := global(mm), perKind(mm)
	mm.treesMu.RUnlock()
	gm, km := treeMockNamed(g, name), treeMockNamed(k, name)
	if (gm == nil) != (km == nil) || (gm != nil && mockBody(gm) != mockBody(km)) {
		t.Fatalf("round %d: global holds %s, per-kind holds %s", round, mockBody(gm), mockBody(km))
	}
}

func TestUpdateUnFilteredAndStagingAgree(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	for i := 0; i < 1000; i++ {
		mm.SetUnFilteredMocks([]*models.Mock{pointLockMock("sess", "staged")})
		cur := treeMockNamed(mm.unfiltered, "sess")
		if cur == nil {
			t.Fatalf("round %d: the staged mock is not in the global tree", i)
		}
		upd := cur.ShallowCopy()
		upd.Spec.HTTPResp.Body = "updated"
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			mm.UpdateUnFilteredMock(cur, upd)
		}()
		go func() {
			defer wg.Done()
			mm.SetUnFilteredMocks([]*models.Mock{pointLockMock("sess", "restaged")})
		}()
		wg.Wait()
		tiersAgree(t, i, mm,
			func(m *MockManager) *TreeDb { return m.unfiltered },
			func(m *MockManager) *TreeDb { return m.unfilteredByKind[models.HTTP] }, "sess")
	}
}

func TestDeleteUnFilteredAndStagingAgree(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	for i := 0; i < 1000; i++ {
		mm.SetUnFilteredMocks([]*models.Mock{pointLockMock("sess", "staged")})
		cur := treeMockNamed(mm.unfiltered, "sess")
		if cur == nil {
			t.Fatalf("round %d: the staged mock is not in the global tree", i)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			mm.DeleteUnFilteredMock(*cur)
		}()
		go func() {
			defer wg.Done()
			mm.SetUnFilteredMocks([]*models.Mock{pointLockMock("sess", "restaged")})
		}()
		wg.Wait()
		tiersAgree(t, i, mm,
			func(m *MockManager) *TreeDb { return m.unfiltered },
			func(m *MockManager) *TreeDb { return m.unfilteredByKind[models.HTTP] }, "sess")
	}
}

func TestDeleteFilteredAndStagingAgree(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	mk := func(body string) *models.Mock {
		m := pointLockPerTestMock("call", body)
		m.Spec.Metadata = nil
		m.Spec.ReqTimestampMock = start.Add(time.Second)
		m.Spec.ResTimestampMock = start.Add(time.Second + time.Millisecond)
		return m
	}
	// SetFilteredMocksWithWindow retains the unfiltered tier, which needs one
	// staged first.
	mm.SetUnFilteredMocks(nil)
	for i := 0; i < 1000; i++ {
		if !mm.SetFilteredMocksWithWindow([]*models.Mock{mk("staged")}, start, end) {
			t.Fatalf("round %d: staging was refused", i)
		}
		cur := treeMockNamed(mm.filtered, "call")
		if cur == nil {
			t.Fatalf("round %d: the staged mock is not in the global tree", i)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			mm.DeleteFilteredMock(*cur)
		}()
		go func() {
			defer wg.Done()
			mm.SetFilteredMocksWithWindow([]*models.Mock{mk("restaged")}, start, end)
		}()
		wg.Wait()
		tiersAgree(t, i, mm,
			func(m *MockManager) *TreeDb { return m.filtered },
			func(m *MockManager) *TreeDb { return m.filteredByKind[models.HTTP] }, "call")
	}
}
