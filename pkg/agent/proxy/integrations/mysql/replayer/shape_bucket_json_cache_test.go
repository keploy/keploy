package replayer

import (
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
)

func testUUIDForSeed(rng *rand.Rand) string {
	const hex = "0123456789abcdef"
	var b [36]byte
	for i := range b {
		switch i {
		case 8, 13, 18, 23:
			b[i] = '-'
		default:
			c := hex[rng.Intn(16)]
			if rng.Intn(4) == 0 && c >= 'a' && c <= 'f' {
				c -= 'a' - 'A'
			}
			b[i] = c
		}
	}
	return string(b[:])
}

// TestMySQL_UnsafeJSONKeyCache_FixedSeedParityBoundAndRace verifies that the
// bounded field-name verdict cache in isMySQLUnsafeJSONUUIDKey matches the
// uncached classifier on every tested key, never exceeds 4,096 entries, and is
// race-free under 200 concurrent callers.
func TestMySQL_UnsafeJSONKeyCache_FixedSeedParityBoundAndRace(t *testing.T) {
	rng := rand.New(rand.NewSource(20261229))
	fixedKeys := []string{
		"", "id", "ids", "customer_id", "order_id", "tenant_id", "value", "groups", "items",
		"nonce", "trace", "trace_id", "traceId", "TRACE_ID", "span", "span_id", "spanId",
		"request_id", "requestId", "req_id", "reqId", "correlation_id", "correlationId",
		"idempotency_key", "idempotencyKey", "session_id", "sessionId", "sid", "token",
		"X-Request-Id", "x-correlation-id", "authorization", "api_key", "csrf_token",
		"  request_id  ", "  order_id  ",
	}
	const extraKeys = 6000
	keys := make([]string, 0, len(fixedKeys)+extraKeys)
	keys = append(keys, fixedKeys...)
	prefixes := []string{"field", "col", "req", "trace", "tok", "cust", "item", "group", "meta", "x_"}
	for i := 0; i < extraKeys; i++ {
		p := prefixes[rng.Intn(len(prefixes))]
		keys = append(keys, fmt.Sprintf("%s_%04d_%x", p, i, rng.Intn(0xffff)))
	}

	const workers = 200
	var wg sync.WaitGroup
	errs := make([]string, workers)
	gate := make(chan struct{})
	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			for j := 0; j < 200; j++ {
				k := keys[(w*31+j*17)%len(keys)]
				got := isMySQLUnsafeJSONUUIDKey(k)
				want := isMySQLUnsafeJSONUUIDKeyUncached(k)
				if got != want {
					errs[w] = fmt.Sprintf("key=%q got=%v want=%v", k, got, want)
					return
				}
			}
		}()
	}
	close(gate)
	wg.Wait()
	for _, e := range errs {
		if e != "" {
			t.Fatalf("unsafe-key cache parity mismatch: %s", e)
		}
	}

	// Drive every generated key serially too so the 4,096 cap is guaranteed hit.
	for _, k := range keys {
		if got, want := isMySQLUnsafeJSONUUIDKey(k), isMySQLUnsafeJSONUUIDKeyUncached(k); got != want {
			t.Fatalf("serial parity mismatch for key=%q: got=%v want=%v", k, got, want)
		}
	}
	if cnt := mysqlUnsafeJSONUUIDKeyCacheCount.Load(); cnt > maxMySQLUnsafeJSONUUIDKeyCache {
		t.Fatalf("cache counter exceeded cap: got %d > %d", cnt, maxMySQLUnsafeJSONUUIDKeyCache)
	}
	actual := 0
	mysqlUnsafeJSONUUIDKeyCache.Range(func(_, _ any) bool {
		actual++
		return true
	})
	if actual > maxMySQLUnsafeJSONUUIDKeyCache {
		t.Fatalf("cache map size exceeded cap: got %d > %d", actual, maxMySQLUnsafeJSONUUIDKeyCache)
	}
}

// TestMySQL_CompoundWaveUUIDMatch_FixedSeedParity verifies that single-pass
// wave extraction + mysqlMatchUUIDPairsForKey produces identical (matched,
// firstRec, ok) verdicts to direct per-key walking across 500 fixed-seed
// payloads (including nested arrays, unsafe sibling keys, and >64-UUID blobs).
func TestMySQL_CompoundWaveUUIDMatch_FixedSeedParity(t *testing.T) {
	rng := rand.New(rand.NewSource(20261230))
	pool := make([]string, 120)
	for i := range pool {
		pool[i] = testUUIDForSeed(rng)
	}

	for trial := 0; trial < 500; trial++ {
		var payload string
		var probeKeys []string
		switch trial % 5 {
		case 0:
			// Flat object with unsafe request_id + 2-item ids array.
			uReq := pool[rng.Intn(len(pool))]
			u1 := pool[rng.Intn(len(pool))]
			u2 := pool[rng.Intn(len(pool))]
			payload = fmt.Sprintf(`{"request_id":"%s","ids":["%s","%s"],"day":"2026-12-28"}`, uReq, u1, u2)
			probeKeys = []string{"ids[]", "request_id", "missing[]"}
		case 1:
			// Nested groups[].ids[] + top-level tenant_id.
			uT := pool[rng.Intn(len(pool))]
			u1 := pool[rng.Intn(len(pool))]
			u2 := pool[rng.Intn(len(pool))]
			u3 := pool[rng.Intn(len(pool))]
			payload = fmt.Sprintf(`{"tenant_id":"%s","groups":[{"ids":["%s","%s"]},{"ids":["%s"]}]}`, uT, u1, u2, u3)
			probeKeys = []string{"tenant_id", "groups[].ids[]", "groups[].missing[]"}
		case 2:
			// Top-level array of filter objects.
			u1 := pool[rng.Intn(len(pool))]
			u2 := pool[rng.Intn(len(pool))]
			payload = fmt.Sprintf(`[{"field":"customer_id","value":"%s"},{"field":"trace_id","trace_id":"%s"},{"field":"status","value":"open"}]`, u1, u2)
			probeKeys = []string{"[].value", "[].trace_id", "[].id"}
		case 3:
			// Bare JSON array of 0..4 UUIDs.
			n := rng.Intn(5)
			parts := make([]string, n)
			for i := 0; i < n; i++ {
				parts[i] = `"` + pool[rng.Intn(len(pool))] + `"`
			}
			payload = `[` + strings.Join(parts, ",") + `]`
			probeKeys = []string{"[]", "ids[]"}
		case 4:
			// Oversized (>64 UUID) array exercising capped fallback parity.
			n := 70 + rng.Intn(15)
			parts := make([]string, n)
			for i := 0; i < n; i++ {
				parts[i] = `"` + pool[rng.Intn(len(pool))] + `"`
			}
			payload = `{"ids":[` + strings.Join(parts, ",") + `]}`
			probeKeys = []string{"ids[]"}
		}

		pairs, capped := mysqlExtractAllJSONIdentityUUIDsForWave(payload)
		for _, pk := range probeKeys {
			isArr := strings.Contains(pk, "[]")
			for q := 0; q < 2; q++ {
				wantUUID := pool[rng.Intn(len(pool))]
				if q == 1 {
					wantUUID = strings.ToUpper(wantUUID)
				}
				var oldMatched bool
				var oldFirst string
				var oldOK bool
				if isArr {
					oldMatched, oldFirst, oldOK = mysqlMatchJSONArrayIdentityUUIDForKey(payload, pk, wantUUID)
				} else {
					_, oldFirst, oldOK = mysqlExtractJSONTopLevelIdentityUUIDForKey(payload, pk)
					oldMatched = oldOK && strings.EqualFold(oldFirst, wantUUID)
				}

				var newMatched bool
				var newFirst string
				var newOK bool
				if !capped {
					newMatched, newFirst, newOK = mysqlMatchUUIDPairsForKey(pairs, pk, wantUUID, isArr)
				} else if isArr {
					newMatched, newFirst, newOK = mysqlMatchJSONArrayIdentityUUIDForKey(payload, pk, wantUUID)
				} else {
					_, newFirst, newOK = mysqlExtractJSONTopLevelIdentityUUIDForKey(payload, pk)
					newMatched = newOK && strings.EqualFold(newFirst, wantUUID)
				}

				if newMatched != oldMatched || newFirst != oldFirst || newOK != oldOK {
					t.Fatalf("trial=%d key=%q want=%s capped=%v: new=(%v,%q,%v) != old=(%v,%q,%v)\npayload=%s",
						trial, pk, wantUUID, capped, newMatched, newFirst, newOK, oldMatched, oldFirst, oldOK, payload)
				}
			}
		}
	}
	mysqlCompoundWaveRecCache.mu.RLock()
	leftover := len(mysqlCompoundWaveRecCache.m)
	mysqlCompoundWaveRecCache.mu.RUnlock()
	if leftover != 0 {
		t.Fatalf("expected 0 retained wave cache entries, got %d", leftover)
	}
}
