package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestAutoLearnedStamp_Step1StillDecides_Step2SkippedPerField verifies
// per-field auto-learned stamp behavior in MayServe / LearnedMarkRule5Lookup:
//   - A field explicitly stamped in Spec.Metadata[keployAutoLearnedNoise] and
//     present in Spec.ReqBodyNoise (e.g. body.region) skips Step 2 (repeats)
//     while Step 1 (inbound/answer origin) still refuses it.
//   - An unstamped mark on the same mock (e.g. body.customer) still runs full
//     Step 1 + Step 2 and refuses customer swaps.
func TestAutoLearnedStamp_Step1StillDecides_Step2SkippedPerField(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	// Earlier test recorded (A, A, B) on BOTH customer and region so Step 2
	// would refuse BOTH fields without a per-field stamp!
	prev1 := makeMayServeMock("prev1", base.Add(1*time.Minute), map[string]string{"body.customer": "acme", "body.region": "eu"}, nil, nil)
	prev2 := makeMayServeMock("prev2", base.Add(2*time.Minute), map[string]string{"body.customer": "acme", "body.region": "eu"}, nil, nil)
	prev3 := makeMayServeMock("prev3", base.Add(3*time.Minute), map[string]string{"body.customer": "globex", "body.region": "us"}, nil, nil)

	own1 := makeMayServeMock("own1", openStart.Add(1*time.Minute), map[string]string{"body.customer": "acme", "body.region": "eu"}, nil, nil)
	own2 := makeMayServeMock("own2", openStart.Add(2*time.Minute), map[string]string{"body.customer": "acme", "body.region": "eu"}, nil, nil)
	own3 := makeMayServeMock("own3", openStart.Add(3*time.Minute), map[string]string{"body.customer": "globex", "body.region": "us"}, nil, nil)

	// Unstamped mark on body.customer + per-field auto-learned stamp on body.region.
	own1.Spec.ReqBodyNoise = map[string][]string{"body.customer": {}}
	stampedOwn1 := mocknoise.CloneWithLearnedNoise(own1, map[string][]string{"body.region": {}})

	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		var out []ClearIDEntry
		for _, k := range []string{"body.customer", "body.region"} {
			if v, ok := m.Spec.Metadata["kv:"+k]; ok && v != "" {
				out = append(out, ClearIDEntry{Field: k, Value: v})
			}
		}
		return out
	}

	all := []*models.Mock{prev1, prev2, prev3, stampedOwn1, own2, own3}
	own := []*models.Mock{stampedOwn1, own2, own3}
	db := newMayServeTestStore(1, all, own, openStart, openEnd, nil)

	// 1. Stamped body.region (eu -> ap, repeating eu,eu,us in shape, NOT in Step 1):
	// Step 2 MUST be skipped -> MayServe ALLOWS!
	if !MayServe(MayServeConfig{
		DB:         db,
		Kind:       models.HTTP,
		ShapeMocks: all,
		Extract:    extract,
	}, stampedOwn1, []ClearIDEntry{{Field: "body.customer", Value: "acme"}, {Field: "body.region", Value: "ap"}}) {
		t.Fatalf("stamped body.region should skip Step 2 repeats in CI and be allowed")
	}

	// 2. Unstamped body.customer on the same mock (acme -> initech):
	// Stamp is per-field, NEVER mock-wide -> Step 2 MUST still refuse!
	if MayServe(MayServeConfig{
		DB:         db,
		Kind:       models.HTTP,
		ShapeMocks: all,
		Extract:    extract,
	}, stampedOwn1, []ClearIDEntry{{Field: "body.customer", Value: "initech"}, {Field: "body.region", Value: "eu"}}) {
		t.Fatalf("legacy unstamped body.customer on same mock MUST still be refused by Step 2")
	}

	// 3. Stamped body.region whose recorded value came in via Step 1 (inbound request):
	// Step 1 MUST still decide and refuse when live value doesn't match inbound!
	dbInbound := newMayServeTestStore(2, all, own, openStart, openEnd, nil)
	ks := dynamicval.NewKnownSet()
	ks.AddInboundFieldValue("body.region", "eu")
	ks.AddInbound("eu")
	dbInbound.inbound = ks
	if MayServe(MayServeConfig{
		DB:         dbInbound,
		Kind:       models.HTTP,
		ShapeMocks: all,
		Extract:    extract,
	}, stampedOwn1, []ClearIDEntry{{Field: "body.customer", Value: "acme"}, {Field: "body.region", Value: "ap"}}) {
		t.Fatalf("Step 1 (inbound origin) MUST still refuse stamped body.region")
	}
}
