package proxy

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func c11DeliveryFixtures(t *testing.T) []struct {
	name  string
	kind  models.Kind
	build func(name string, req, res time.Time) *models.Mock
} {
	t.Helper()
	// Register Redis pop and Postgres SKIP LOCKED predicates matching
	// enterprise Redis and integrations/pkg/postgres/v3/types/request_key.go.
	t.Cleanup(models.RegisterMessageDelivery(models.REDIS, func(m *models.Mock) bool {
		if m == nil || m.Kind != models.REDIS {
			return false
		}
		return strings.EqualFold(m.Spec.Metadata["operation"], "LPOP") ||
			strings.EqualFold(m.Spec.Metadata["operation"], "BLPOP")
	}))
	t.Cleanup(models.RegisterMessageDelivery(models.PostgresV3, func(m *models.Mock) bool {
		if m == nil || m.Kind != models.PostgresV3 || m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Query == nil {
			return false
		}
		return strings.Contains(strings.ToUpper(m.Spec.PostgresV3.Query.SQLNormalized), "SKIP LOCKED")
	}))

	return []struct {
		name  string
		kind  models.Kind
		build func(name string, req, res time.Time) *models.Mock
	}{
		{
			name: "SQS",
			kind: models.HTTP,
			build: func(name string, req, res time.Time) *models.Mock {
				return bootSQSJSONDelivery(name, req, res, `{"Messages":[{"MessageId":"msg-1","Body":"job-1"}]}`)
			},
		},
		{
			name: "Redis",
			kind: models.REDIS,
			build: func(name string, req, res time.Time) *models.Mock {
				m := &models.Mock{
					Version: models.GetVersion(),
					Name:    name,
					Kind:    models.REDIS,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":      "mocks",
							"operation": "BLPOP",
							"lifetime":  models.MetadataLifetimePerTest,
						},
						ReqTimestampMock: req,
						ResTimestampMock: res,
					},
					TestModeInfo: models.TestModeInfo{IsFiltered: true},
				}
				m.DeriveLifetime()
				return m
			},
		},
		{
			name: "Postgres",
			kind: models.PostgresV3,
			build: func(name string, req, res time.Time) *models.Mock {
				m := &models.Mock{
					Version: models.GetVersion(),
					Name:    name,
					Kind:    models.PostgresV3,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":     "mocks",
							"lifetime": models.MetadataLifetimePerTest,
						},
						PostgresV3: &models.PostgresV3Spec{
							Type: models.PostgresV3TypeQuery,
							Query: &models.PostgresV3QuerySpec{
								SQLNormalized: "SELECT id FROM jobs WHERE status = $1 ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED",
							},
						},
						ReqTimestampMock: req,
						ResTimestampMock: res,
					},
					TestModeInfo: models.TestModeInfo{IsFiltered: true},
				}
				m.DeriveLifetime()
				return m
			},
		},
		{
			name: "MySQL_COM_QUERY",
			kind: models.MySQL,
			build: func(name string, req, res time.Time) *models.Mock {
				m := &models.Mock{
					Version: models.GetVersion(),
					Name:    name,
					Kind:    models.MySQL,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":             "mocks",
							"requestOperation": "COM_QUERY",
							"lifetime":         models.MetadataLifetimePerTest,
						},
						MySQLRequests: []mysql.Request{
							{
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
									Message: &mysql.QueryPacket{Query: "SELECT id FROM jobs WHERE status = 'pending' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED"},
								},
							},
						},
						MySQLResponses: []mysql.Response{
							{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{Type: "TextResultSet"},
									Message: &mysql.TextResultSet{
										ColumnCount: 1,
										Rows:        []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "job-1"}}}},
									},
								},
							},
						},
						ReqTimestampMock: req,
						ResTimestampMock: res,
					},
					TestModeInfo: models.TestModeInfo{IsFiltered: true},
				}
				m.DeriveLifetime()
				return m
			},
		},
		{
			name: "MySQL_COM_STMT_EXECUTE",
			kind: models.MySQL,
			build: func(name string, req, res time.Time) *models.Mock {
				execReq := mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
						Message: &mysql.StmtExecutePacket{StatementID: 7},
					},
				}
				execReq.SetStoredQuery("SELECT id FROM jobs WHERE queue = ? ORDER BY id LIMIT 1 FOR SHARE SKIP LOCKED")
				m := &models.Mock{
					Version: models.GetVersion(),
					Name:    name,
					Kind:    models.MySQL,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":             "mocks",
							"requestOperation": "COM_STMT_EXECUTE",
							"lifetime":         models.MetadataLifetimePerTest,
						},
						MySQLRequests: []mysql.Request{execReq},
						MySQLResponses: []mysql.Response{
							{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{Type: "BinaryProtocolResultSet"},
									Message: &mysql.BinaryProtocolResultSet{
										ColumnCount: 1,
										Rows:        []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "job-1"}}}},
									},
								},
							},
						},
						ReqTimestampMock: req,
						ResTimestampMock: res,
					},
					TestModeInfo: models.TestModeInfo{IsFiltered: true},
				}
				m.DeriveLifetime()
				return m
			},
		},
	}
}

func containsMockName(list []*models.Mock, name string) bool {
	for _, m := range list {
		if m != nil && m.Name == name {
			return true
		}
	}
	return false
}

// TestExactPoolDeliverySingleServe_Table pins C11-1 across SQS, Redis,
// Postgres, and MySQL (text + prepared) in BOTH orders:
//   - test_first_then_pause: omitted test claims a pool message delivery,
//     marking outsideState.deliveryUsed so the next pause never re-serves it;
//   - pause_first_then_test: earlier pause consumes a pool message delivery
//     into outsideState.deliveryUsed so the omitted test refuses it as a
//     candidate (including across a test retry!);
//   - retry_releases_only_own_claim: retrying the test that claimed the
//     delivery unmarks deliveryUsed so the retry can claim it again, while
//     another test's retry never unmarks it.
func TestExactPoolDeliverySingleServe_Table(t *testing.T) {
	fixtures := c11DeliveryFixtures(t)
	reqAt := exactT0.Add(60 * time.Millisecond)
	resAt := exactT0.Add(65 * time.Millisecond)

	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			probe := fx.build("probe-"+fx.name, reqAt, resAt)
			if !models.IsMessageDelivery(probe) {
				t.Fatalf("precondition failed: %s fixture must satisfy models.IsMessageDelivery", fx.name)
			}

			t.Run("test_first_then_pause", func(t *testing.T) {
				deliv := fx.build("deliv-tfp-"+fx.name, reqAt, resAt)
				mm := stagedManager(t, []*models.Mock{deliv}, nil)
				mm.SetPoolNames([]string{deliv.Name})
				mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})

				// Left-out test opens with deliv as a candidate and claims it.
				mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{deliv})
				inTest, err := mm.GetFilteredMocksInWindow()
				if err != nil {
					t.Fatalf("GetFilteredMocksInWindow: %v", err)
				}
				if !containsMockName(inTest, deliv.Name) {
					t.Fatalf("omitted-1 must see unclaimed delivery %s", deliv.Name)
				}
				if !mm.DeleteFilteredMock(*inTest[0]) {
					t.Fatalf("omitted-1 failed to claim delivery %s", deliv.Name)
				}

				// Pause opens: delivery must be hidden from all outside reads
				// and refused on every consume door (including through heldScope).
				mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})
				outPool, _, ok := mm.OutsideTestPool(fx.kind)
				if !ok {
					t.Fatal("OutsideTestPool returned ok=false in pause")
				}
				if containsMockName(outPool, deliv.Name) {
					t.Fatalf("pause OutsideTestPool re-offered already-claimed %s delivery %s", fx.name, deliv.Name)
				}
				unfilt, err := mm.GetUnFilteredMocks()
				if err != nil {
					t.Fatalf("GetUnFilteredMocks: %v", err)
				}
				if containsMockName(unfilt, deliv.Name) {
					t.Fatalf("pause GetUnFilteredMocks re-offered already-claimed %s delivery %s", fx.name, deliv.Name)
				}
				flt, err := mm.GetFilteredMocks()
				if err != nil {
					t.Fatalf("GetFilteredMocks: %v", err)
				}
				if containsMockName(flt, deliv.Name) {
					t.Fatalf("pause GetFilteredMocks re-offered already-claimed %s delivery %s", fx.name, deliv.Name)
				}
				if !mm.MockSpent(deliv.Name) {
					t.Fatalf("pause MockSpent(%s) = false, want true", deliv.Name)
				}
				if mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("pause DeleteFilteredMock double-delivered %s delivery %s", fx.name, deliv.Name)
				}
				if mm.DeleteUnFilteredMock(*deliv) {
					t.Fatalf("pause DeleteUnFilteredMock double-delivered %s delivery %s", fx.name, deliv.Name)
				}
				if mm.MarkMockAsUsed(*deliv) {
					t.Fatalf("pause MarkMockAsUsed double-delivered %s delivery %s", fx.name, deliv.Name)
				}
				// Verify heldScope wrapper also hides and refuses it.
				held := &heldScope{roundScope: roundScope{MockManager: mm}, heldIn: mm.activeReadView()}
				heldPool, _, heldOK := held.OutsideTestPool(fx.kind)
				if !heldOK || containsMockName(heldPool, deliv.Name) {
					t.Fatalf("heldScope OutsideTestPool re-offered claimed %s delivery %s (ok=%v)", fx.name, deliv.Name, heldOK)
				}
				if held.DeleteFilteredMock(*deliv) {
					t.Fatalf("heldScope DeleteFilteredMock double-delivered %s delivery %s", fx.name, deliv.Name)
				}
			})

			t.Run("pause_first_then_test", func(t *testing.T) {
				deliv := fx.build("deliv-pft-"+fx.name, reqAt, resAt)
				mm := stagedManager(t, []*models.Mock{deliv}, nil)
				mm.SetPoolNames([]string{deliv.Name})
				mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})

				// Earlier pause consumes the delivery first.
				outPool, _, ok := mm.OutsideTestPool(fx.kind)
				if !ok || !containsMockName(outPool, deliv.Name) {
					t.Fatalf("pause must see unclaimed %s delivery %s", fx.name, deliv.Name)
				}
				if !mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("pause failed to consume %s delivery %s", fx.name, deliv.Name)
				}
				if mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("pause must not double-deliver %s delivery %s", fx.name, deliv.Name)
				}

				// Left-out test opens with deliv as a candidate: must NOT see or consume it.
				mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{deliv})
				inTest, err := mm.GetFilteredMocksInWindow()
				if err != nil {
					t.Fatalf("GetFilteredMocksInWindow: %v", err)
				}
				if containsMockName(inTest, deliv.Name) {
					t.Fatalf("omitted-1 saw pause-consumed %s delivery %s as candidate", fx.name, deliv.Name)
				}
				flt, err := mm.GetFilteredMocks()
				if err != nil {
					t.Fatalf("GetFilteredMocks: %v", err)
				}
				if containsMockName(flt, deliv.Name) {
					t.Fatalf("omitted-1 GetFilteredMocks saw pause-consumed %s delivery %s", fx.name, deliv.Name)
				}
				if !mm.MockSpent(deliv.Name) {
					t.Fatalf("omitted-1 MockSpent(%s) = false, want true", deliv.Name)
				}
				if !mm.IsRecordingUsed(deliv) {
					t.Fatalf("omitted-1 IsRecordingUsed(%s) = false, want true", deliv.Name)
				}
				if mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("omitted-1 DeleteFilteredMock double-delivered pause-consumed %s delivery %s", fx.name, deliv.Name)
				}
				if mm.MarkMockAsUsed(*deliv) {
					t.Fatalf("omitted-1 MarkMockAsUsed double-delivered pause-consumed %s delivery %s", fx.name, deliv.Name)
				}

				// Retrying omitted-1 must NEVER unmark a pause-consumed delivery!
				mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{deliv})
				inRetry, err := mm.GetFilteredMocksInWindow()
				if err != nil {
					t.Fatalf("GetFilteredMocksInWindow on retry: %v", err)
				}
				if containsMockName(inRetry, deliv.Name) {
					t.Fatalf("omitted-1 retry saw pause-consumed %s delivery %s", fx.name, deliv.Name)
				}
				if mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("omitted-1 retry double-delivered pause-consumed %s delivery %s", fx.name, deliv.Name)
				}
			})

			t.Run("retry_releases_only_own_claim", func(t *testing.T) {
				deliv := fx.build("deliv-retry-"+fx.name, reqAt, resAt)
				mm := stagedManager(t, []*models.Mock{deliv}, nil)
				mm.SetPoolNames([]string{deliv.Name})
				mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})

				// omitted-1 claims the delivery.
				mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{deliv})
				if !mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("omitted-1 failed to claim %s delivery %s", fx.name, deliv.Name)
				}

				// A different test omitted-2 (and its retry) must NOT see, claim, or unmark omitted-1's delivery.
				mm.ServeExactTestConcurrent("omitted-2", nil, []*models.Mock{deliv})
				if mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("omitted-2 must not claim delivery already taken by omitted-1")
				}
				mm.ServeExactTestConcurrent("omitted-2", nil, []*models.Mock{deliv})
				if mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("omitted-2 retry must not unmark or claim omitted-1's delivery")
				}

				// Retrying omitted-1 itself releases omitted-1's claim + deliveryUsed mark,
				// so omitted-1 receives its delivery again on retry.
				mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{deliv})
				inRetry, err := mm.GetFilteredMocksInWindow()
				if err != nil {
					t.Fatalf("GetFilteredMocksInWindow on omitted-1 retry: %v", err)
				}
				if !containsMockName(inRetry, deliv.Name) {
					t.Fatalf("omitted-1 retry must see its released %s delivery %s", fx.name, deliv.Name)
				}
				if !mm.DeleteFilteredMock(*inRetry[0]) {
					t.Fatalf("omitted-1 retry failed to re-claim %s delivery %s", fx.name, deliv.Name)
				}

				// Subsequent pause must still refuse the re-claimed delivery.
				mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})
				outPool, _, ok := mm.OutsideTestPool(fx.kind)
				if !ok || containsMockName(outPool, deliv.Name) {
					t.Fatalf("pause after omitted-1 retry re-offered %s delivery %s", fx.name, deliv.Name)
				}
				if mm.DeleteFilteredMock(*deliv) {
					t.Fatalf("pause after omitted-1 retry double-delivered %s delivery %s", fx.name, deliv.Name)
				}
			})
		})
	}
}

// TestExactPoolDelivery_ReleaseExactTestAndNextSetReset verifies:
//   - ReleaseExactTest reclaiming a pre-notBefore test claim unmarks
//     deliveryUsed so the test can re-claim it;
//   - ReleaseExactTest does not unmark an outside pause-consumed delivery;
//   - Staging a second test set with identical mock names resets epoch state;
//   - A disk-backed DiskMocks store preserves delivery classification and
//     never double-delivers or busy-loops on spilled SQS/MySQL deliveries.
func TestExactPoolDelivery_ReleaseExactTestAndNextSetReset(t *testing.T) {
	reqAt := exactT0.Add(60 * time.Millisecond)
	resAt := exactT0.Add(65 * time.Millisecond)

	t.Run("release_exact_test_reclaim", func(t *testing.T) {
		deliv := bootSQSJSONDelivery("sqs-reclaim", reqAt, resAt, `{"Messages":[{"MessageId":"r1","Body":"job"}]}`)
		mm := stagedManager(t, []*models.Mock{deliv}, nil)
		mm.SetPoolNames([]string{deliv.Name})
		mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})

		mm.ServeExactTestConcurrent("omitted-reclaim", nil, []*models.Mock{deliv})
		if !mm.DeleteFilteredMock(*deliv) {
			t.Fatal("initial claim failed")
		}
		// Reclaim everything consumed before now+1s (simulating pre-send straggler reclaim).
		mm.ReleaseExactTest("omitted-reclaim", time.Now().Add(time.Second))

		inTest, err := mm.GetFilteredMocksInWindow()
		if err != nil {
			t.Fatalf("GetFilteredMocksInWindow after ReleaseExactTest: %v", err)
		}
		if !containsMockName(inTest, deliv.Name) {
			t.Fatal("reclaimed delivery must become visible again to the test")
		}
		if !mm.DeleteFilteredMock(*inTest[0]) {
			t.Fatal("reclaimed delivery must be claimable again by the test")
		}
		mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})
		if mm.DeleteFilteredMock(*deliv) {
			t.Fatal("pause must refuse delivery after re-claim")
		}
	})

	t.Run("next_set_same_name_resets", func(t *testing.T) {
		deliv1 := bootSQSJSONDelivery("sqs-same-name", reqAt, resAt, `{"Messages":[{"MessageId":"s1","Body":"set1"}]}`)
		mm := stagedManager(t, []*models.Mock{deliv1}, nil)
		mm.SetPoolNames([]string{deliv1.Name})
		mm.ServeExactPool(models.PoolKeyNone, []string{deliv1.Name})

		mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{deliv1})
		if !mm.DeleteFilteredMock(*deliv1) {
			t.Fatal("set 1 omitted-1 failed to claim sqs-same-name")
		}
		mm.ServeExactPool(models.PoolKeyNone, []string{deliv1.Name})
		if mm.DeleteFilteredMock(*deliv1) {
			t.Fatal("set 1 pause must refuse sqs-same-name")
		}

		// Set 2 with the exact same name must start fresh.
		deliv2 := bootSQSJSONDelivery("sqs-same-name", reqAt, resAt, `{"Messages":[{"MessageId":"s2","Body":"set2"}]}`)
		mm.SetMocksWithWindow([]*models.Mock{deliv2}, nil, models.BaseTime, exactT0.Add(time.Second))
		mm.SetPoolNames([]string{deliv2.Name})
		mm.ServeExactPool(models.PoolKeyNone, []string{deliv2.Name})
		if !mm.DeleteFilteredMock(*deliv2) {
			t.Fatal("set 2 pause must deliver its own fresh sqs-same-name once")
		}
		if mm.DeleteFilteredMock(*deliv2) {
			t.Fatal("set 2 pause must not double-deliver sqs-same-name")
		}
	})

	t.Run("disk_backed_spilled_sqs_and_mysql_single_delivery", func(t *testing.T) {
		bigBody := `{"Messages":[{"MessageId":"big-c11","Body":"` + strings.Repeat("x", responseSpillMinBytes+1024) + `"}]}`
		sqsBig := bootSQSJSONDelivery("sqs-disk-c11", reqAt, resAt, bigBody)
		mysqlSkip := &models.Mock{
			Version: models.GetVersion(),
			Name:    "mysql-disk-c11",
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":             "mocks",
					"requestOperation": "COM_QUERY",
					"lifetime":         models.MetadataLifetimePerTest,
				},
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Query: "SELECT id FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED"},
						},
					},
				},
				MySQLResponses: []mysql.Response{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Type: "TextResultSet"},
							Message: &mysql.TextResultSet{
								ColumnCount: 1,
								Rows:        []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "job-disk"}}}},
							},
						},
					},
				},
				ReqTimestampMock: reqAt,
				ResTimestampMock: resAt,
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true},
		}
		mysqlSkip.DeriveLifetime()

		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		defer func() { _ = disk.Close() }()
		if err := disk.Add(sqsBig); err != nil {
			t.Fatalf("disk.Add sqs: %v", err)
		}
		if err := disk.Add(mysqlSkip); err != nil {
			t.Fatalf("disk.Add mysql: %v", err)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		loaded, err := disk.LoadBefore(exactT0.Add(time.Second))
		if err != nil {
			t.Fatalf("disk.LoadBefore: %v", err)
		}
		if len(loaded) != 2 {
			t.Fatalf("expected 2 loaded disk mocks, got %d", len(loaded))
		}
		var loadedSQS, loadedMySQL *models.Mock
		for _, m := range loaded {
			switch m.Name {
			case sqsBig.Name:
				loadedSQS = m
			case mysqlSkip.Name:
				loadedMySQL = m
			}
		}
		if loadedSQS == nil || !loadedSQS.HasSpilledResponse() || loadedSQS.Spec.HTTPResp != nil {
			t.Fatal("expected spilled SQS mock with nil HTTPResp from DiskMocks")
		}
		if loadedMySQL == nil || !models.IsMessageDelivery(loadedMySQL) {
			t.Fatal("expected MySQL SKIP LOCKED mock from DiskMocks to satisfy IsMessageDelivery")
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(loaded, nil, models.BaseTime, exactT0.Add(time.Second))
		mm.SetPoolNames([]string{loadedSQS.Name, loadedMySQL.Name})
		mm.ServeExactPool(models.PoolKeyNone, []string{loadedSQS.Name, loadedMySQL.Name})

		// Test-first on spilled SQS, pause-first on MySQL SKIP LOCKED.
		if !mm.DeleteFilteredMock(*loadedMySQL) {
			t.Fatal("pause failed to consume disk-loaded MySQL SKIP LOCKED delivery")
		}
		mm.ServeExactTestConcurrent("omitted-disk", nil, []*models.Mock{loadedSQS, loadedMySQL})
		inTest, err := mm.GetFilteredMocksInWindow()
		if err != nil {
			t.Fatalf("GetFilteredMocksInWindow: %v", err)
		}
		if containsMockName(inTest, loadedMySQL.Name) {
			t.Fatal("omitted-disk must not see pause-consumed MySQL SKIP LOCKED delivery")
		}
		if !containsMockName(inTest, loadedSQS.Name) {
			t.Fatal("omitted-disk must see unclaimed spilled SQS delivery")
		}
		if !mm.DeleteFilteredMock(*loadedSQS) {
			t.Fatal("omitted-disk failed to claim spilled SQS delivery")
		}
		if mm.DeleteFilteredMock(*loadedMySQL) {
			t.Fatal("omitted-disk must refuse pause-consumed MySQL SKIP LOCKED delivery")
		}

		// Pause after omitted-disk: BOTH deliveries must be hidden and refused (no poll busy-loop).
		mm.ServeExactPool(models.PoolKeyNone, []string{loadedSQS.Name, loadedMySQL.Name})
		httpPool, _, _ := mm.OutsideTestPool(models.HTTP)
		mysqlPool, _, _ := mm.OutsideTestPool(models.MySQL)
		if containsMockName(httpPool, loadedSQS.Name) || containsMockName(mysqlPool, loadedMySQL.Name) {
			t.Fatalf("pause must hide both consumed disk deliveries (http=%v mysql=%v)", poolNames(httpPool), poolNames(mysqlPool))
		}
		if mm.DeleteFilteredMock(*loadedSQS) || mm.DeleteFilteredMock(*loadedMySQL) {
			t.Fatal("pause must refuse both consumed disk deliveries")
		}
	})
}

// TestExactPoolDelivery_ConcurrentRace exercises concurrent claims, pauses,
// retries, and reads under -race to verify lock ordering and single-serve.
func TestExactPoolDelivery_ConcurrentRace(t *testing.T) {
	reqAt := exactT0.Add(60 * time.Millisecond)
	resAt := exactT0.Add(65 * time.Millisecond)

	// Subtest 1: deterministic two-phase race (omitted test claims concurrently,
	// then pause attempts concurrently) — fails on untouched base (wins == 2).
	t.Run("phased_test_then_pause_single_win", func(t *testing.T) {
		for iter := 0; iter < 5; iter++ {
			deliv := bootSQSJSONDelivery("sqs-race-phased", reqAt, resAt, `{"Messages":[{"MessageId":"race","Body":"once"}]}`)
			mm := stagedManager(t, []*models.Mock{deliv}, nil)
			mm.SetPoolNames([]string{deliv.Name})
			mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})
			mm.ServeExactTestConcurrent("omitted-race", nil, []*models.Mock{deliv})

			var wins atomic.Int64
			runBurst := func() {
				var wg sync.WaitGroup
				start := make(chan struct{})
				for g := 0; g < 4; g++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						for j := 0; j < 10; j++ {
							_, _, _ = mm.OutsideTestPool(models.HTTP)
							_, _ = mm.GetFilteredMocksInWindow()
							if mm.DeleteFilteredMock(*deliv) {
								wins.Add(1)
							}
						}
					}()
				}
				close(start)
				wg.Wait()
			}

			runBurst()
			if got := wins.Load(); got != 1 {
				t.Fatalf("iter %d phase 1 (test): wins = %d, want 1", iter, got)
			}
			mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})
			runBurst()
			if got := wins.Load(); got != 1 {
				t.Fatalf("iter %d phase 2 (pause after test): wins = %d, want 1", iter, got)
			}
		}
	})

	// Subtest 2: unbarriered concurrent view transitions + consumers under -race.
	t.Run("concurrent_view_switch_race", func(t *testing.T) {
		for iter := 0; iter < 10; iter++ {
			deliv := bootSQSJSONDelivery("sqs-race", reqAt, resAt, `{"Messages":[{"MessageId":"race","Body":"once"}]}`)
			mm := stagedManager(t, []*models.Mock{deliv}, nil)
			mm.SetPoolNames([]string{deliv.Name})
			mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})

			var wins atomic.Int64
			var wg sync.WaitGroup
			start := make(chan struct{})

			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for j := 0; j < 20; j++ {
						_, _, _ = mm.OutsideTestPool(models.HTTP)
						_, _ = mm.GetFilteredMocksInWindow()
						if mm.DeleteFilteredMock(*deliv) {
							wins.Add(1)
						}
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				mm.ServeExactTestConcurrent("omitted-race", nil, []*models.Mock{deliv})
				mm.ServeExactPool(models.PoolKeyNone, []string{deliv.Name})
			}()
			close(start)
			wg.Wait()

			if got := wins.Load(); got != 1 {
				t.Fatalf("iter %d: concurrent test/pause delivery wins = %d, want 1", iter, got)
			}
		}
	})
}

// TestExactPoolDelivery_EmptyPollsNotMarked verifies that empty/idle polls
// (empty SQS ReceiveMessage and 0-row MySQL SKIP LOCKED) are NOT marked in
// deliveryUsed and keep answering across startup, pause, and test views.
func TestExactPoolDelivery_EmptyPollsNotMarked(t *testing.T) {
	reqAt := exactT0.Add(60 * time.Millisecond)
	resAt := exactT0.Add(65 * time.Millisecond)

	emptySQS := bootSQSJSONDelivery("sqs-empty-poll", reqAt, resAt, `{}`)
	emptyMySQL := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mysql-empty-poll",
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":             "mocks",
				"requestOperation": "COM_QUERY",
				"lifetime":         models.MetadataLifetimePerTest,
			},
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Query: "SELECT id FROM solid_queue_ready_executions LIMIT 3 FOR UPDATE SKIP LOCKED"},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "TextResultSet"},
						Message: &mysql.TextResultSet{ColumnCount: 1},
					},
				},
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
		TestModeInfo: models.TestModeInfo{IsFiltered: true},
	}
	emptyMySQL.DeriveLifetime()

	for _, poll := range []*models.Mock{emptySQS, emptyMySQL} {
		t.Run(poll.Name, func(t *testing.T) {
			if models.IsMessageDelivery(poll) {
				t.Fatalf("%s must not be classified as IsMessageDelivery", poll.Name)
			}
			mm := stagedManager(t, []*models.Mock{poll}, nil)
			mm.SetPoolNames([]string{poll.Name})
			mm.ServeExactWorker([]string{poll.Name})
			mm.ServeExactPool("startup", []string{poll.Name})

			// Consumed in startup pause -> worker recording stays available (not deliveryUsed).
			if !mm.DeleteFilteredMock(*poll) {
				t.Fatalf("startup pause failed to serve %s", poll.Name)
			}
			// Next pause still sees and serves it.
			mm.ServeExactPool("gap-1", []string{poll.Name})
			pool, _, ok := mm.OutsideTestPool(poll.Kind)
			if !ok || !containsMockName(pool, poll.Name) {
				t.Fatalf("gap-1 must still offer empty poll %s", poll.Name)
			}
			if !mm.DeleteFilteredMock(*poll) {
				t.Fatalf("gap-1 failed to re-serve empty poll %s", poll.Name)
			}
			// Omitted test still sees it as a candidate (never hidden by deliveryUsed).
			mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{poll})
			inTest, err := mm.GetFilteredMocksInWindow()
			if err != nil {
				t.Fatalf("GetFilteredMocksInWindow: %v", err)
			}
			if !containsMockName(inTest, poll.Name) {
				t.Fatalf("omitted-1 must still see empty poll %s", poll.Name)
			}
		})
	}
}
