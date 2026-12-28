package record

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
)

// clientAddrHooks notes the client_addr each test case has as
// BeforeTestCaseInsert sees it.
type clientAddrHooks struct {
	BaseRecordHooks
	mu   sync.Mutex
	seen []string
}

func (h *clientAddrHooks) BeforeTestCaseInsert(_ context.Context, info *TestCaseContext) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen = append(h.seen, info.TestCase.ClientAddr)
	return nil
}

// record.omitClientAddr keeps a test case's client_addr (the caller's
// address) from the hooks and the store alike; without it both see it.
func TestARecordedTestCaseKeepsItsCallerUnlessOmitClientAddr(t *testing.T) {
	for _, omit := range []bool{false, true} {
		var mu sync.Mutex
		var stored []string
		db := &recTestDB{beforeInsert: func(tc *models.TestCase) {
			mu.Lock()
			defer mu.Unlock()
			stored = append(stored, tc.ClientAddr)
		}}
		hooks := &clientAddrHooks{}
		cfg := &config.Config{}
		cfg.Record.OmitClientAddr = omit
		lr := startLiveRecordingWithConfig(t, db, db, cfg, hooks)
		lr.sendTestCase(&models.TestCase{Name: "test-1", Kind: models.HTTP, ClientAddr: "192.0.2.10:51234"})
		deadline := time.Now().Add(10 * time.Second)
		for lr.insertedCount("test-1") == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("omitClientAddr=%v: test-1 was never saved", omit)
			}
			time.Sleep(5 * time.Millisecond)
		}
		lr.stop(true)

		want := "192.0.2.10:51234"
		if omit {
			want = ""
		}
		mu.Lock()
		gotStored := append([]string(nil), stored...)
		mu.Unlock()
		hooks.mu.Lock()
		gotHook := append([]string(nil), hooks.seen...)
		hooks.mu.Unlock()
		if len(gotStored) != 1 || gotStored[0] != want {
			t.Fatalf("omitClientAddr=%v: the store got client_addr %q, want [%q]", omit, gotStored, want)
		}
		if len(gotHook) != 1 || gotHook[0] != want {
			t.Fatalf("omitClientAddr=%v: BeforeTestCaseInsert saw client_addr %q, want [%q]", omit, gotHook, want)
		}
	}
}
