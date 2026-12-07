package record

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSetRoll_GenericPerTestNotCarriedSessionPreambleKept proves that OSS
// test-set rollover carries a Generic connection's session preamble into the
// next set while excluding later per-test Generic exchanges even though all
// Generic exchanges carry type="config".
func TestSetRoll_GenericPerTestNotCarriedSessionPreambleKept(t *testing.T) {
	ctx := context.Background()
	ro := &countRoller{limit: 1 << 30}
	sr := newSetRoll(zap.NewNop(), ro, noopDocStore{}, "test-set-0", nil, nil)
	if !sr.rolls() {
		t.Fatal("expected setRoll to enable rolling with noopDocStore")
	}
	cur := sr.first()
	t0 := time.Date(2026, 12, 6, 16, 10, 0, 0, time.UTC)

	mkGeneric := func(name, stated string, at time.Time) *models.Mock {
		return &models.Mock{
			Version:      models.Version("api.keploy.io/v1beta1"),
			Name:         name,
			Kind:         models.GENERIC,
			ConnectionID: "conn-1",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "config",
					models.MetadataLifetimeKey: stated,
					"destAddr":                 "10.0.0.9:19420",
				},
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "REQ"}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "RESP"}}}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
	}

	preamble := mkGeneric("mock-generic-preamble", models.MetadataLifetimeSession, t0)
	sr.wrote(ctx, cur, preamble, []byte("name: mock-generic-preamble\nkind: Generic\n"), "yaml", nil, nil)

	const perTestCount = 8
	for i := 0; i < perTestCount; i++ {
		name := fmt.Sprintf("mock-generic-pertest-%d", i)
		m := mkGeneric(name, models.MetadataLifetimePerTest, t0.Add(time.Duration(i+1)*time.Second))
		sr.wrote(ctx, cur, m, []byte(fmt.Sprintf("name: %s\nkind: Generic\n", name)), "yaml", nil, nil)
	}

	sr.mu.Lock()
	defer sr.mu.Unlock()

	if len(sr.carry) != 1 {
		var names []string
		for _, c := range sr.carry {
			names = append(names, c.name)
		}
		t.Fatalf("rollover carried %d mocks (%v), want 1 (session preamble only)", len(sr.carry), names)
	}
	if sr.carry[0].name != "mock-generic-preamble" {
		t.Fatalf("carried mock = %q, want mock-generic-preamble", sr.carry[0].name)
	}
}
