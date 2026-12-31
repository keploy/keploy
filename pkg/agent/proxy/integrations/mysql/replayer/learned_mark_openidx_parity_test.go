package replayer_test

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_LearnedMarkOpenIdx_RandomParity proves across 64 seeded random
// shapes (mixing constants, repeating customers, all-distinct request IDs,
// compound <rest>:<uuid>, pod-suffix hostnames, 4-digit numbers, booleans,
// and millis-uuid values) that the pre-warmed cached openIdx path
// (rule5Prewarmed == true) returns the exact same filterLearnedNoise decision
// as a fresh uncached lookup (openIdx == nil) on every candidate and live call,
// including under concurrent callers with -race.
func TestMySQL_LearnedMarkOpenIdx_RandomParity(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	const sqlText = "SELECT val FROM parity_r38 WHERE c0 = ? AND c1 = ? AND c2 = ?"

	uuids := []string{
		"7c9e6679-7425-40de-944b-e07fc1f90ae7",
		"a81bc81b-dead-4e5d-abff-90865d1e13b1",
		"3f2504e0-4f89-41d3-9a0c-0305e82c3301",
		"550e8400-e29b-41d4-a716-446655440000",
		"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
		"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed",
		"c0a80101-7425-40de-944b-e07fc1f90ae7",
		"d4f8a210-4f89-41d3-9a0c-0305e82c3309",
	}

	rng := rand.New(rand.NewSource(20261230))
	genVal := func(kind, idx int) string {
		switch kind {
		case 0: // single constant
			return "const-val"
		case 1: // repeating customer (2-3 distinct with repeats)
			return fmt.Sprintf("cust-%c", 'a'+(idx%3))
		case 2: // all-distinct request ID
			return fmt.Sprintf("req-%06d-%d", idx, rng.Intn(9000)+1000)
		case 3: // compound cust:<uuid> (all-distinct raw, differing rests!)
			return fmt.Sprintf("cust-%c:%s", 'a'+(idx%3), uuids[idx%len(uuids)])
		case 4: // compound same-rest <uuid>
			return fmt.Sprintf("tenant-one:%s", uuids[idx%len(uuids)])
		case 5: // 4-digit number (exempt)
			return fmt.Sprintf("%04d", 1000+(idx%3))
		case 6: // boolean flag (exempt)
			if idx%2 == 0 {
				return "true"
			}
			return "false"
		case 7: // deployment pod hostname
			pods := []string{"web-7d8f9a1b2c-x4k9p", "web-7d8f9a1b2c-m2n8q", "web-9a1c3e5f70-p7z3r"}
			return pods[idx%len(pods)]
		default: // millis-uuid
			return fmt.Sprintf("%d-%s", 1735516800000+idx*1000, uuids[idx%len(uuids)])
		}
	}

	mkMock := func(name string, p0, p1, p2 string, at time.Time, ord int64, learned map[string][]string) *models.Mock {
		m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: p0},
			{Type: uint16(mysql.FieldTypeVarString), Value: p1},
			{Type: uint16(mysql.FieldTypeVarString), Value: p2},
		}, at, ord)
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.Spec.ReqBodyNoise = learned
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		return m
	}

	sameKeySet := func(a, b map[string][]string) bool {
		if len(a) != len(b) {
			return false
		}
		for k := range a {
			if _, ok := b[k]; !ok {
				return false
			}
		}
		return true
	}

	for shape := 0; shape < 64; shape++ {
		k0, k1, k2 := rng.Intn(9), rng.Intn(9), rng.Intn(9)
		nRec := 2 + rng.Intn(5)
		learned := map[string][]string{
			"parameters.0.value": {},
			"parameters.1.value": {},
			"parameters.2.value": {},
		}
		mocks := make([]*models.Mock, 0, nRec)
		names := make([]string, 0, nRec)
		for i := 0; i < nRec; i++ {
			m := mkMock(
				fmt.Sprintf("s%d-m%d", shape, i),
				genVal(k0, i),
				genVal(k1, i),
				genVal(k2, i),
				t0.Add(time.Duration(10+i)*time.Second),
				int64(i+1),
				learned,
			)
			mocks = append(mocks, m)
			names = append(names, m.Name)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(mocks, nil, t0.Add(5*time.Second), t0.Add(60*time.Second))
		mm.ServeExactTest(fmt.Sprintf("T%d", shape), mocks)
		_ = names

		type probe struct {
			req mysql.Request
			dc  *wire.DecodeContext
		}
		probes := make([]probe, 4)
		for p := 0; p < 4; p++ {
			idx := nRec + p
			if p == 0 {
				idx = 0
			}
			req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: genVal(k0, idx)},
				{Type: uint16(mysql.FieldTypeVarString), Value: genVal(k1, idx)},
				{Type: uint16(mysql.FieldTypeVarString), Value: genVal(k2, idx)},
			})
			dc.Database = "shop"
			probes[p] = probe{req: req, dc: dc}
		}

		var wg sync.WaitGroup
		for _, pr := range probes {
			pr := pr
			wg.Add(2)
			for g := 0; g < 2; g++ {
				go func() {
					defer wg.Done()
					for _, cand := range mocks {
						prewarmed, gotCached, gotUncached := replayer.LearnedMarkOpenIdxParityForTest(
							mm, pr.req, sqlText, 3, pr.dc, cand, mocks, learned,
						)
						if !prewarmed {
							t.Errorf("shape %d: expected prewarmed openIdx", shape)
							return
						}
						if !sameKeySet(gotCached, gotUncached) {
							t.Errorf("shape %d (kinds=%d,%d,%d) cand=%s parity mismatch: cached=%v uncached=%v",
								shape, k0, k1, k2, cand.Name, gotCached, gotUncached)
						}
					}
				}()
			}
		}
		wg.Wait()
		mm.Close()
	}
}
