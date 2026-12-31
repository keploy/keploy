package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makePGPortalMock(name, class, sql, cmdComplete string, rows []string, at time.Time) *models.Mock {
	pgRows := make([]models.PostgresV3Cells, 0, len(rows))
	for _, r := range rows {
		pgRows = append(pgRows, models.PostgresV3Cells{{Value: r}})
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Class:         class,
					SQLNormalized: sql,
					Response: &models.PostgresV3Response{
						CommandComplete: cmdComplete,
						Rows:            pgRows,
					},
				},
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func firstPGMockName(t *testing.T, mm *MockManager) string {
	t.Helper()
	mocks, err := mm.GetFilteredMocksByKind(models.PostgresV3)
	if err != nil {
		t.Fatalf("GetFilteredMocksByKind error: %v", err)
	}
	if len(mocks) == 0 {
		return ""
	}
	return mocks[0].Name
}

func TestPortalSuspendedOutsideStoreBehavior(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("one_row_flag_refresher_across_three_tests_stays_latest_after_consume", func(t *testing.T) {
		mOff := makePGPortalMock("flag-off", "read", "SELECT val FROM flags WHERE k = $1", "PORTAL_SUSPENDED", []string{"off"}, base)
		mOn := makePGPortalMock("flag-on", "read", "SELECT val FROM flags WHERE k = $1", "PORTAL_SUSPENDED", []string{"on"}, base.Add(time.Second))
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		mm.SetFilteredMocks([]*models.Mock{mOff, mOn})
		mm.ServeExactWorker([]string{"flag-off", "flag-on"})

		var got []string
		for _, tc := range []string{"test-1", "test-2", "test-3"} {
			mm.ServeExactTest(tc, nil)
			name := firstPGMockName(t, mm)
			got = append(got, name)
			pick := mOff
			if name == mOn.Name {
				pick = mOn
			}
			if !mm.DeleteFilteredMock(*pick) {
				t.Fatalf("%s: failed to consume %s", tc, pick.Name)
			}
		}
		want := []string{"flag-off", "flag-on", "flag-on"}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	})

	t.Run("one_row_flag_refresher_three_reads_in_one_test", func(t *testing.T) {
		mOff := makePGPortalMock("flag-off", "read", "SELECT val FROM flags WHERE k = $1", "PORTAL_SUSPENDED", []string{"off"}, base)
		mOn := makePGPortalMock("flag-on", "read", "SELECT val FROM flags WHERE k = $1", "PORTAL_SUSPENDED", []string{"on"}, base.Add(time.Second))
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		mm.SetFilteredMocks([]*models.Mock{mOff, mOn})
		mm.ServeExactWorker([]string{"flag-off", "flag-on"})
		mm.ServeExactTest("test-1", nil)

		var got []string
		for i := 0; i < 3; i++ {
			name := firstPGMockName(t, mm)
			got = append(got, name)
			pick := mOff
			if name == mOn.Name {
				pick = mOn
			}
			if !mm.DeleteFilteredMock(*pick) {
				t.Fatalf("read %d: failed to consume %s", i, pick.Name)
			}
		}
		want := []string{"flag-off", "flag-on", "flag-on"}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	})

	t.Run("one_row_queue_drain_loop_terminates_in_second_test", func(t *testing.T) {
		mJob := makePGPortalMock("job-1", "read", "SELECT id FROM jobs WHERE status = 'queued' LIMIT 1", "PORTAL_SUSPENDED", []string{"job-1"}, base)
		mEmpty := makePGPortalMock("job-empty", "read", "SELECT id FROM jobs WHERE status = 'queued' LIMIT 1", "SELECT 0", nil, base.Add(time.Second))
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		mm.SetFilteredMocks([]*models.Mock{mJob, mEmpty})
		mm.ServeExactWorker([]string{"job-1", "job-empty"})

		mm.ServeExactTest("test-1", nil)
		if first := firstPGMockName(t, mm); first != "job-1" {
			t.Fatalf("test-1 read 1 = %s, want job-1", first)
		}
		if !mm.DeleteFilteredMock(*mJob) {
			t.Fatal("test-1: failed to consume job-1")
		}
		if second := firstPGMockName(t, mm); second != "job-empty" {
			t.Fatalf("test-1 read 2 = %s, want job-empty", second)
		}
		if !mm.DeleteFilteredMock(*mEmpty) {
			t.Fatal("test-1: failed to consume job-empty")
		}

		mm.ServeExactTest("test-2", nil)
		if next := firstPGMockName(t, mm); next != "job-empty" {
			t.Fatalf("test-2 read 1 = %s, want job-empty (not endless job-1 loop)", next)
		}
	})

	t.Run("insert_returning_with_portal_suspended_refused_on_second_call_in_test", func(t *testing.T) {
		mIns := makePGPortalMock("ins-1", "write", "INSERT INTO audit(name) VALUES($1) RETURNING id", "PORTAL_SUSPENDED", []string{"42"}, base)
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		mm.SetFilteredMocks([]*models.Mock{mIns})
		mm.ServeExactWorker([]string{"ins-1"})
		mm.ServeExactTest("test-1", nil)

		if !mm.DeleteFilteredMock(*mIns) {
			t.Fatal("first INSERT ... RETURNING consume must succeed")
		}
		if mm.DeleteFilteredMock(*mIns) {
			t.Fatal("second INSERT ... RETURNING consume in same test must be refused")
		}
	})

	t.Run("three_page_portal_read_keeps_p1_p2_p3_order_in_first_test", func(t *testing.T) {
		p1 := makePGPortalMock("p1", "read", "SELECT id FROM big_table", "PORTAL_SUSPENDED", []string{"1", "2"}, base)
		p2 := makePGPortalMock("p2", "read", "SELECT id FROM big_table", "PORTAL_SUSPENDED", []string{"3", "4"}, base.Add(time.Second))
		p3 := makePGPortalMock("p3", "read", "SELECT id FROM big_table", "SELECT 2", []string{"5", "6"}, base.Add(2*time.Second))
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		mm.SetFilteredMocks([]*models.Mock{p1, p2, p3})
		mm.ServeExactWorker([]string{"p1", "p2", "p3"})
		mm.ServeExactTest("test-1", nil)

		byName := map[string]*models.Mock{"p1": p1, "p2": p2, "p3": p3}
		var got []string
		for i := 0; i < 3; i++ {
			name := firstPGMockName(t, mm)
			got = append(got, name)
			if !mm.DeleteFilteredMock(*byName[name]) {
				t.Fatalf("page %d: failed to consume %s", i+1, name)
			}
		}
		want := []string{"p1", "p2", "p3"}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v (page 2 must not be skipped)", got, want)
			}
		}
	})
}
