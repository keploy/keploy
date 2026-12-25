package replay

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// backfillCases are three tests with recorded windows at 1s, 2s and 3s.
func backfillCases() []*models.TestCase {
	return []*models.TestCase{
		{Name: "test-1", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: attrAt(1000)}, HTTPResp: models.HTTPResp{Timestamp: attrAt(1100)}},
		{Name: "test-2", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: attrAt(2000)}, HTTPResp: models.HTTPResp{Timestamp: attrAt(2100)}},
		{Name: "test-3", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: attrAt(3000)}, HTTPResp: models.HTTPResp{Timestamp: attrAt(3100)}},
	}
}

// upsertActualTestMockMapping attributes a consumed mock by its RECORDED time:
// one recorded outside the test's window is not listed under it. Reusable-tier
// mocks (session/connection/config) and DNS are the documented exceptions the
// window filter always keeps, and a mock with no recorded time is kept as
// before.
func TestUpsertActualTestMockMappingFiltersByTheRecordedWindow(t *testing.T) {
	tcReq, tcResp := attrAt(3000), attrAt(3100)
	session := func() models.MockState {
		st := consumedAt("mock-session", 500, models.Updated, false)
		st.Lifetime = models.LifetimeSession
		return st
	}
	conn := func() models.MockState {
		st := consumedAt("mock-conn", 500, models.Updated, false)
		st.Lifetime = models.LifetimeConnection
		return st
	}
	dns := func() models.MockState {
		st := consumedAt("mock-dns", 500, models.Updated, false)
		st.Kind = models.DNS
		return st
	}
	untimed := func() models.MockState {
		st := consumedAt("mock-untimed", 0, models.Deleted, false)
		st.ReqTimestampMock, st.ResTimestampMock = "", ""
		return st
	}
	for _, tc := range []struct {
		name string
		st   models.MockState
		keep bool
	}{
		{"recorded before the window", consumedAt("mock-boot", 500, models.Updated, false), false},
		{"recorded in the window", consumedAt("mock-in", 3050, models.Deleted, false), true},
		{"recorded after the window", consumedAt("mock-tail", 3500, models.Deleted, false), false},
		{"session tier is kept", session(), true},
		{"connection tier is kept", conn(), true},
		{"DNS is kept", dns(), true},
		{"no recorded time is kept", untimed(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapping := &models.Mapping{}
			upsertActualTestMockMapping(mapping, "test-3", []models.MockState{tc.st}, tcReq, tcResp)
			if got := mappedNames(mapping, "test-3")[tc.st.Name]; got != tc.keep {
				t.Fatalf("%s mapped to test-3 = %v, want %v", tc.st.Name, got, tc.keep)
			}
		})
	}
	// With no window (an old recording), nothing is filtered.
	mapping := &models.Mapping{}
	upsertActualTestMockMapping(mapping, "test-3", []models.MockState{consumedAt("mock-boot", 500, models.Updated, false)}, time.Time{}, time.Time{})
	if !mappedNames(mapping, "test-3")["mock-boot"] {
		t.Fatal("with no window a mock must be mapped as before")
	}
}

// A reusable-tier mock recorded before the set's first test is startup
// traffic: the mappings backfill lists it in the startup section, which every
// test's mapping load merges, and not under the test whose drain caught it. A
// Redis client reconnecting during test-3 used to attribute the HELLO recorded
// before test-1 to test-3.
func TestAMappingsBackfillMapsABootReusableMockToStartup(t *testing.T) {
	a := newCarryOverAttribution(backfillCases())
	mapping := &models.Mapping{}
	hello := consumedAt("mock-5", 500, models.Updated, false)
	hello.Kind = models.GENERIC
	hello.Lifetime = models.LifetimeSession
	own := consumedAt("mock-16", 3050, models.Deleted, false)

	a.mapConsumed(mapping, "test-3", attrAt(3000), attrAt(3100), []models.MockState{hello, own})

	if mappedNames(mapping, "test-3")["mock-5"] {
		t.Fatal("the boot HELLO was attributed to test-3, which only consumed it")
	}
	if !mappedNames(mapping, "test-3")["mock-16"] {
		t.Fatal("test-3's own in-window mock is not mapped to it")
	}
	if len(mapping.Startup) != 1 || mapping.Startup[0].Name != "mock-5" {
		t.Fatalf("startup section = %+v, want [mock-5]", mapping.Startup)
	}
}

// The boot routing is by recorded time: a reusable-tier mock recorded during
// a later test's window keeps the window filter's behavior (it stays with the
// test that consumed it), since the startup band is what it does not belong
// to.
func TestAMappingsBackfillKeepsAReusableMockRecordedInATestWithItsConsumer(t *testing.T) {
	a := newCarryOverAttribution(backfillCases())
	mapping := &models.Mapping{}
	late := consumedAt("mock-late", 2050, models.Deleted, false)
	late.Lifetime = models.LifetimeSession

	a.mapConsumed(mapping, "test-3", attrAt(3000), attrAt(3100), []models.MockState{late})

	if !mappedNames(mapping, "test-3")["mock-late"] {
		t.Fatal("a reusable mock recorded in test-2's window is not mapped to its consumer")
	}
	for _, e := range mapping.Startup {
		if e.Name == "mock-late" {
			t.Fatal("a mock recorded after the first test was listed as startup traffic")
		}
	}
}
