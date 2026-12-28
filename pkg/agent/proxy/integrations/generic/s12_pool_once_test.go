package generic_test

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeS12PoolOnceMock(name, req, resp string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: models.String,
					Data: req,
				}},
			}},
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: models.String,
					Data: resp,
				}},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func decodeS12PoolOnceResp(t *testing.T, resps []models.Payload) string {
	t.Helper()
	if len(resps) == 0 || len(resps[0].Message) == 0 {
		return ""
	}
	msg := resps[0].Message[0]
	if msg.Type == "binary" {
		b, err := base64.StdEncoding.DecodeString(msg.Data)
		if err != nil {
			t.Fatalf("base64 decode: %v", err)
		}
		return string(b)
	}
	return msg.Data
}

// TestGenericS12PoolWriteSpendsOnceAndKeepsNonPoolStartupRepeat verifies both
// sides of per-mock S12 background pool gating:
//  1. An S12 background pool write with a receipt-only answer ("OK\n") answers
//     Call 1, refuses Calls 2..3 between tests, and is reported in
//     SpentBackground(GENERIC).
//  2. A non-pool app-start write in an S12-armed set still repeats at app start.
func TestGenericS12PoolWriteSpendsOnceAndKeepsNonPoolStartupRepeat(t *testing.T) {
	t.Run("receipt_only_pool_write_spends_once", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		ctx := context.Background()
		logger := zap.NewNop()
		now := time.Now()
		start := now.Add(time.Second)

		pool := makeS12PoolOnceMock("mock-pool-receipt", "WRITE 1", "OK\n", now)
		own := makeS12PoolOnceMock("mock-own-ping", "PING", "OWN1", start.Add(100*time.Millisecond))

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{
			TestCase: "test-0",
			Start:    start,
			End:      start.Add(900 * time.Millisecond),
		}})
		mm.SetMocksWithWindow([]*models.Mock{own}, []*models.Mock{pool}, models.BaseTime, now.Add(time.Hour))
		poolNames := []string{pool.Name}
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE 1")}, mm)
		if err1 != nil || !ok1 || decodeS12PoolOnceResp(t, resp1) != "OK\n" {
			t.Fatalf("call 1 of receipt-only pool write: ok=%v resp=%q err=%v, want OK\\n", ok1, decodeS12PoolOnceResp(t, resp1), err1)
		}
		for call := 2; call <= 3; call++ {
			okN, respN, errN := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE 1")}, mm)
			if errN != nil {
				t.Fatalf("call %d err: %v", call, errN)
			}
			if okN {
				t.Fatalf("call %d of receipt-only S12 pool write answered %q; want miss", call, decodeS12PoolOnceResp(t, respN))
			}
		}
		spent := mm.SpentBackground(models.GENERIC)
		if len(spent) != 1 || spent[0].Name != pool.Name {
			var names []string
			for _, m := range spent {
				names = append(names, m.Name)
			}
			t.Fatalf("SpentBackground(GENERIC) = %v, want [%s]", names, pool.Name)
		}
	})

	t.Run("non_pool_app_start_write_still_repeats_under_s12", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		ctx := context.Background()
		logger := zap.NewNop()
		now := time.Now()
		start := now.Add(time.Second)

		poolOther := makeS12PoolOnceMock("mock-pool-other", "OTHER 1", "OTH0", now)
		startupWrite := makeS12PoolOnceMock("mock-startup-write", "WRITE BOOT 1", "BOOTDATA", now.Add(10*time.Millisecond))
		own := makeS12PoolOnceMock("mock-own-ping", "PING", "OWN1", start.Add(100*time.Millisecond))

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{
			TestCase: "test-0",
			Start:    start,
			End:      start.Add(900 * time.Millisecond),
		}})
		mm.SetMocksWithWindow([]*models.Mock{own}, []*models.Mock{poolOther, startupWrite}, models.BaseTime, now.Add(time.Hour))
		// Arm S12 routing with ONLY poolOther in the background pool; startupWrite
		// is in the app-start pool view but NOT in the S12 background pool.
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{poolOther.Name}, nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{poolOther.Name, startupWrite.Name})

		for call := 1; call <= 2; call++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE BOOT 1")}, mm)
			if err != nil || !ok || decodeS12PoolOnceResp(t, resp) != "BOOTDATA" {
				t.Fatalf("call %d of non-pool app-start write under S12: ok=%v resp=%q err=%v, want BOOTDATA", call, ok, decodeS12PoolOnceResp(t, resp), err)
			}
		}
	})
}
