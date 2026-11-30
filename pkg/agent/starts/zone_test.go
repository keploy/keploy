package starts

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestStampZoneCarriesProcessTimezoneWithoutMutatingSharedOrigin(t *testing.T) {
	r := New(nil, time.Second)
	r.Zone("7", "UTC")

	shared := &models.Origin{Clock: "proxy:run-1"}
	m := &models.Mock{Name: "mock-1", ConnectionID: "7", Origin: shared}
	r.StampZone(m)

	if m.Origin == nil || m.Origin.Timezone != "UTC" || m.Origin.Clock != "proxy:run-1" {
		t.Fatalf("StampZone got %+v; want Clock=proxy:run-1 Timezone=UTC", m.Origin)
	}
	if shared.Timezone != "" {
		t.Fatalf("StampZone mutated shared origin in place: %+v", shared)
	}

	// Late mock stamped via Metadata["connID"] after ForgetZone still gets the zone.
	r.ForgetZone("7")
	late := &models.Mock{Name: "mock-2", Spec: models.MockSpec{Metadata: map[string]string{"connID": "7"}}}
	r.StampZone(late)
	if late.Origin == nil || late.Origin.Timezone != "UTC" {
		t.Fatalf("late StampZone got %+v; want Timezone=UTC", late.Origin)
	}

	// Unnoted or empty-zone connection leaves Origin nil.
	r.Zone("8", "")
	unknown := &models.Mock{Name: "mock-3", ConnectionID: "8"}
	r.StampZone(unknown)
	if unknown.Origin != nil {
		t.Fatalf("unknown zone connection got origin %+v; want nil", unknown.Origin)
	}
}

func TestStampOriginAndStampZonePreserveEachOther(t *testing.T) {
	c := newCommander()
	c.born[42] = at(0)
	c.comm[42], c.argv[42] = "app", []string{"./app"}
	r := New(c, time.Second)
	r.NoteOrigin("9", 42)
	r.Zone("9", "America/New_York")

	// Zone first, then Origin.
	m1 := &models.Mock{Name: "m1", ConnectionID: "9", Origin: &models.Origin{Clock: "proxy:run-1"}}
	r.StampZone(m1)
	r.StampOrigin(m1)
	if m1.Origin == nil || m1.Origin.Comm != "app" || m1.Origin.Timezone != "America/New_York" || m1.Origin.Clock != "proxy:run-1" {
		t.Fatalf("zone-then-origin got %+v", m1.Origin)
	}

	// Origin first, then Zone.
	m2 := &models.Mock{Name: "m2", ConnectionID: "9", Origin: &models.Origin{Clock: "proxy:run-1"}}
	r.StampOrigin(m2)
	r.StampZone(m2)
	if m2.Origin == nil || m2.Origin.Comm != "app" || m2.Origin.Timezone != "America/New_York" || m2.Origin.Clock != "proxy:run-1" {
		t.Fatalf("origin-then-zone got %+v", m2.Origin)
	}
}
