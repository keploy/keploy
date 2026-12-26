package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_MappedToOtherTestRefused verifies that a changed
// call never receives a recording assigned to another test in mappings.yaml
// (integrations.BorrowedByChangedCall), covering both:
//   - (SQL Server Rails EXEC sp_executesql text ID U11 in test-2 vs
//     test-1's mapped U7 recording), and
//   - mapped-write (changed write PUT W_EXTRA in test-1 vs test-2's mapped W2
//     recording),
//
// while preserving exact matches and the open test's own recordings.
func TestGeneric_MappedToOtherTestRefused(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recAt.Add(time.Hour)

	mkTDS01 := func(sql string) []byte {
		u := utf16.Encode([]rune(sql))
		payload := make([]byte, len(u)*2)
		for i, r := range u {
			binary.LittleEndian.PutUint16(payload[i*2:], r)
		}
		hdr := make([]byte, 8)
		hdr[0] = 0x01 // SQL Batch
		hdr[1] = 0x01 // EOM
		binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(payload)))
		hdr[6] = 1
		return append(hdr, payload...)
	}

	mkBin := func(name string, req, resp []byte, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
	}

	mkStr := func(name, req, resp string, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
	}

	t.Run("tds_tds_rails_text_id_u11_in_test2_refuses_test1_mapped_u7", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "1")
		reqU7 := mkTDS01("EXEC sp_executesql N'SELECT [uaccounts].[id], [uaccounts].[name] FROM [uaccounts] WHERE [uaccounts].[id] = @0', N'@0 nvarchar(4000)', @0 = N'U7'")
		reqU11 := mkTDS01("EXEC sp_executesql N'SELECT [uaccounts].[id], [uaccounts].[name] FROM [uaccounts] WHERE [uaccounts].[id] = @0', N'@0 nvarchar(4000)', @0 = N'U11'")
		mU7 := mkBin("mock-t1-u7", reqU7, []byte("U7_CUSTOMER_07_700"), recAt, models.LifetimeSession)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
		mm.SetColdCacheOwnersWithSource(map[string]string{mU7.Name: "test-1"}, nil, nil, false, true)
		mm.SetMocksWithWindow(nil, []*models.Mock{mU7}, models.BaseTime, recAt.Add(2*time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mU7.Name}, nil)
		mm.ServeExactTest("test-2", nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{reqU11}, mm); err == nil && ok {
			t.Fatalf("U11 in test-2 MUST NOT receive test-1's mapped U7 recording, got resp=%+v", resp)
		}
	})

	t.Run("mapped_write_extra_changed_write_in_test1_refuses_test2_mapped_w2", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "1")
		mW1 := mkStr("mock-t1-w1", "PUT W1 v1\n", "TAG:W1\n", recAt, models.LifetimePerTest)
		mW2 := mkStr("mock-t2-w2", "PUT W2 v2\n", "TAG:W2\n", recAt.Add(5*time.Second), models.LifetimeSession)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
		mm.SetColdCacheOwnersWithSource(map[string]string{
			mW1.Name: "test-1",
			mW2.Name: "test-2",
		}, nil, nil, false, true)
		mm.SetMocksWithWindow([]*models.Mock{mW1}, []*models.Mock{mW2}, models.BaseTime, recAt.Add(2*time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mW2.Name}, nil)
		mm.ServeExactTest("test-1", []*models.Mock{mW1})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// First call: own W1 succeeds.
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("PUT W1 v1\n")}, mm)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "TAG:W1\n" {
			t.Fatalf("own W1 call MUST serve TAG:W1: ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		// Second call: extra changed write in test-1 MUST NOT steal test-2's mapped W2!
		if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("PUT W_EXTRA v_extra\n")}, mm); err2 == nil && ok2 {
			t.Fatalf("mapped-write: extra changed write in test-1 MUST NOT steal test-2's mapped W2, got resp=%+v", resp2)
		}
	})

	t.Run("overlapping_shared_candidate_own_uuid_served_changed_amount_skipped", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "1")
		// File lists both r1 and r2 under test-1 (static dedup overlap).
		// test-2 opens and receives r2 as a shared candidate (Concurrent).
		// An INSERT differing only by test-2's own fresh UUID + now() MUST be
		// served; the same call with a changed amount MUST be skipped/refused.
		for _, tc := range []struct {
			name   string
			r1     *models.Mock
			r2     *models.Mock
			badAmt []byte
			good   []byte
		}{
			{
				name:   "tds_sql_insert",
				r1:     mkBin("overlap-tds-r1", mkTDS01("INSERT INTO audit (id, amount, ts) VALUES ('f47ac10b-58cc-4372-a567-0e02b2c3d479', 100, '2026-12-26T10:00:00Z')"), []byte("OK-R1"), recAt, models.LifetimePerTest),
				r2:     mkBin("overlap-tds-r2", mkTDS01("INSERT INTO audit (id, amount, ts) VALUES ('9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d', 100, '2026-12-26T10:00:01Z')"), []byte("OK-R2"), recAt.Add(time.Second), models.LifetimePerTest),
				badAmt: mkTDS01("INSERT INTO audit (id, amount, ts) VALUES ('6ba7b810-9dad-41d1-80b4-00c04fd430c8', 999, '2026-12-26T11:00:00Z')"),
				good:   mkTDS01("INSERT INTO audit (id, amount, ts) VALUES ('6ba7b810-9dad-41d1-80b4-00c04fd430c8', 100, '2026-12-26T11:00:00Z')"),
			},
			{
				name:   "json_insert",
				r1:     mkStr("overlap-json-r1", `{"op":"insert","table":"audit","id":"f47ac10b-58cc-4372-a567-0e02b2c3d479","amount":100,"ts":"2026-12-26T10:00:00Z"}`, "OK-R1", recAt, models.LifetimePerTest),
				r2:     mkStr("overlap-json-r2", `{"op":"insert","table":"audit","id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","amount":100,"ts":"2026-12-26T10:00:01Z"}`, "OK-R2", recAt.Add(time.Second), models.LifetimePerTest),
				badAmt: []byte(`{"op":"insert","table":"audit","id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8","amount":999,"ts":"2026-12-26T11:00:00Z"}`),
				good:   []byte(`{"op":"insert","table":"audit","id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8","amount":100,"ts":"2026-12-26T11:00:00Z"}`),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r2Shared := tc.r2.DeepCopy()
				r2Shared.TestModeInfo.Concurrent = true

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				allRec := []*models.Mock{tc.r1, tc.r2}
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range allRec {
						cp := m.DeepCopy()
						if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
				mm.SetColdCacheOwnersWithSource(map[string]string{
					tc.r1.Name: "test-1",
					tc.r2.Name: "test-1",
				}, nil, nil, false, true)
				mm.SetMocksWithWindow([]*models.Mock{r2Shared}, nil, models.BaseTime, recAt.Add(2*time.Hour))
				mm.ServeExactTestConcurrent("test-2", nil, []*models.Mock{r2Shared})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				// Changed amount (100 -> 999) MUST be skipped/refused.
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.badAmt}, mm); err == nil && ok {
					t.Fatalf("shared candidate with changed amount must be refused, got resp=%+v", resp)
				}
				// Own fresh UUID + moved timestamp MUST be served.
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.good}, mm)
				if err != nil || !ok || len(resp) == 0 {
					t.Fatalf("shared candidate differing only by own UUID + now() must serve OK-R2: ok=%v resp=%+v err=%v", ok, resp, err)
				}
			})
		}
	})
}
