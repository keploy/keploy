package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestExactPoolClaimed_OrderedLastNotHidden_UnderExactViewVerify pins that a
// pool recording already claimed by a test (via ServeExactTest or
// ServeExactTestConcurrent) is ordered LAST in subsequent gap pool views and
// pre-send pool views (never ahead of unclaimed pool recordings), and is NEVER
// hidden from gap reads -- under exactViewVerify=true (Switch TestMain).
func TestExactPoolClaimed_OrderedLastNotHidden_UnderExactViewVerify(t *testing.T) {
	t.Run("dated_post_write_claimed_ordered_last_not_hidden_pool_and_presend", func(t *testing.T) {
		m1 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "audit-1",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":      "HTTP_CLIENT",
					"operation": "POST",
				},
				ReqTimestampMock: exactT0.Add(60 * time.Millisecond),
				ResTimestampMock: exactT0.Add(65 * time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://upstream.example/audit",
					Body:   `{"event":"login"}`,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"seq":1}`},
			},
		}
		m2 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "audit-2",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":      "HTTP_CLIENT",
					"operation": "POST",
				},
				ReqTimestampMock: exactT0.Add(120 * time.Millisecond),
				ResTimestampMock: exactT0.Add(125 * time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://upstream.example/audit",
					Body:   `{"event":"login"}`,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"seq":2}`},
			},
		}
		mm := stagedManager(t, []*models.Mock{m1}, []*models.Mock{m2})
		mm.ServeExactPool(models.PoolKeyNone, []string{"audit-1", "audit-2"})

		// Omitted test claims audit-1 via ServeExactTestConcurrent while both
		// stay in the pool slice.
		mm.ServeExactTestConcurrent("omitted-write", nil, []*models.Mock{m1})
		inTest, err := mm.GetFilteredMocksInWindow()
		if err != nil {
			t.Fatalf("GetFilteredMocksInWindow in test: %v", err)
		}
		equalNames(t, "omitted test sees audit-1", inTest, "audit-1")
		if !mm.DeleteFilteredMock(*inTest[0]) {
			t.Fatal("omitted test failed to claim audit-1")
		}

		// Gap pool view: audit-2 (unclaimed) must come BEFORE audit-1 (claimed),
		// and audit-1 must still be visible (never hidden) under exactViewVerify.
		mm.ServeExactPool(models.PoolKeyNone, []string{"audit-1", "audit-2"})
		poolUnfilt, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks in gap: %v", err)
		}
		equalNames(t, "gap GetUnFilteredMocks orders unclaimed before claimed", poolUnfilt, "audit-2", "audit-1")

		outPool, _, ok := mm.OutsideTestPool(models.HTTP)
		if !ok {
			t.Fatal("OutsideTestPool returned ok=false in gap")
		}
		equalNames(t, "gap OutsideTestPool orders unclaimed before claimed", outPool, "audit-2", "audit-1")

		// Pre-send pool view (non-shared shownOf path) must also order unclaimed
		// first without panicking under exactViewVerify or hiding audit-1.
		mm.ServeExactTestPreSend("next-test", nil, nil, false, nil, nil)
		pspPool, _, ok := mm.OutsideTestPool(models.HTTP)
		if !ok {
			t.Fatal("OutsideTestPool in preSendPool returned ok=false")
		}
		equalNames(t, "preSendPool orders unclaimed before claimed", pspPool, "audit-2", "audit-1")

		// Next set staged with the SAME mock names ("audit-1", "audit-2") must
		// clear prior-set claims so audit-1 returns to recorded order.
		mm.SetMocksWithWindow([]*models.Mock{m1.DeepCopy()}, []*models.Mock{m2.DeepCopy()}, models.BaseTime, exactT0.Add(time.Second))
		mm.ServeExactPool(models.PoolKeyNone, []string{"audit-1", "audit-2"})
		set2Pool, _, ok := mm.OutsideTestPool(models.HTTP)
		if !ok {
			t.Fatal("OutsideTestPool in set 2 returned ok=false")
		}
		equalNames(t, "next set with same names clears prior claims", set2Pool, "audit-1", "audit-2")
	})

	t.Run("dated_get_read_claimed_ordered_last_not_hidden", func(t *testing.T) {
		r1 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "get-1",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "HTTP_CLIENT", "operation": "GET"},
				ReqTimestampMock: exactT0.Add(10 * time.Millisecond),
				ResTimestampMock: exactT0.Add(15 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://upstream.example/cfg"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"v":1}`},
			},
		}
		r2 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "get-2",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "HTTP_CLIENT", "operation": "GET"},
				ReqTimestampMock: exactT0.Add(50 * time.Millisecond),
				ResTimestampMock: exactT0.Add(55 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://upstream.example/cfg"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"v":2}`},
			},
		}
		mm := stagedManager(t, []*models.Mock{r1}, []*models.Mock{r2})
		mm.ServeExactPool(models.PoolKeyNone, []string{"get-1", "get-2"})
		mm.ServeExactTest("t1", []*models.Mock{r1})
		if !mm.DeleteFilteredMock(*r1) {
			t.Fatal("t1 failed to consume get-1")
		}
		mm.ServeExactPool(models.PoolKeyNone, []string{"get-1", "get-2"})
		outPool, _, ok := mm.OutsideTestPool(models.HTTP)
		if !ok {
			t.Fatal("OutsideTestPool returned ok=false")
		}
		equalNames(t, "gap orders unclaimed get-2 before claimed get-1", outPool, "get-2", "get-1")
	})

	t.Run("generic_and_untagged_post_sole_claimed_recording_stays_visible_in_gap", func(t *testing.T) {
		gen := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "gen-cache-1",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: exactT0.Add(20 * time.Millisecond),
				ResTimestampMock: exactT0.Add(25 * time.Millisecond),
			},
		}
		post := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "oauth-token-1",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "HTTP_CLIENT", "operation": "POST"},
				ReqTimestampMock: exactT0.Add(30 * time.Millisecond),
				ResTimestampMock: exactT0.Add(35 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://auth.example/oauth/token", Body: `{"grant":"client_credentials"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"token":"tok-1"}`},
			},
		}
		mm := stagedManager(t, []*models.Mock{gen, post}, nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{"gen-cache-1", "oauth-token-1"})
		mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{gen, post})
		if !mm.DeleteFilteredMock(*gen) || !mm.DeleteFilteredMock(*post) {
			t.Fatal("omitted-1 failed to claim generic and untagged POST recordings")
		}
		mm.ServeExactPool(models.PoolKeyNone, []string{"gen-cache-1", "oauth-token-1"})

		genPool, _, ok := mm.OutsideTestPool(models.GENERIC)
		if !ok {
			t.Fatal("OutsideTestPool(GENERIC) ok=false")
		}
		equalNames(t, "sole claimed GENERIC remains visible in gap", genPool, "gen-cache-1")

		httpPool, _, ok := mm.OutsideTestPool(models.HTTP)
		if !ok {
			t.Fatal("OutsideTestPool(HTTP) ok=false")
		}
		equalNames(t, "sole claimed untagged POST remains visible in gap", httpPool, "oauth-token-1")
	})

	t.Run("mysql_update_claimed_ordered_last_and_disjoint_pool_nil", func(t *testing.T) {
		upd1 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "mysql-upd-1",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":             "mocks",
					"requestOperation": "COM_QUERY",
				},
				ReqTimestampMock: exactT0.Add(40 * time.Millisecond),
				ResTimestampMock: exactT0.Add(45 * time.Millisecond),
			},
		}
		upd2 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "mysql-upd-2",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":             "mocks",
					"requestOperation": "COM_QUERY",
				},
				ReqTimestampMock: exactT0.Add(90 * time.Millisecond),
				ResTimestampMock: exactT0.Add(95 * time.Millisecond),
			},
		}
		mm := stagedManager(t, []*models.Mock{upd1}, []*models.Mock{upd2})
		mm.ServeExactPool(models.PoolKeyNone, []string{"mysql-upd-1", "mysql-upd-2"})
		mm.ServeExactTestConcurrent("omitted-mysql", nil, []*models.Mock{upd1})
		if !mm.DeleteFilteredMock(*upd1) {
			t.Fatal("omitted-mysql failed to claim mysql-upd-1")
		}
		mm.ServeExactPool(models.PoolKeyNone, []string{"mysql-upd-1", "mysql-upd-2"})
		mysqlPool, _, ok := mm.OutsideTestPool(models.MySQL)
		if !ok {
			t.Fatal("OutsideTestPool(MySQL) ok=false")
		}
		equalNames(t, "gap orders unclaimed mysql-upd-2 before claimed mysql-upd-1", mysqlPool, "mysql-upd-2", "mysql-upd-1")

		// Disjoint pool slice allocates no poolOwnedClaimed map and keeps normal ordering.
		mm.ServeExactPool(models.PoolKeyNone, []string{"mysql-upd-2"})
		if v := mm.exactView(); v == nil || v.poolOwnedClaimed != nil {
			t.Fatalf("disjoint pool view poolOwnedClaimed = %v, want nil", v.poolOwnedClaimed)
		}
		disjointPool, _, ok := mm.OutsideTestPool(models.MySQL)
		if !ok {
			t.Fatal("OutsideTestPool(MySQL) disjoint ok=false")
		}
		equalNames(t, "disjoint pool contains only mysql-upd-2", disjointPool, "mysql-upd-2")
	})
}
