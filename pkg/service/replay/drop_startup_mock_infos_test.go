package replay

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// legacyDropStartupMockInfos mirrors the original slice-scanning implementation
// that allocated a fresh startup map on every call, kept here solely as the
// oracle for old-vs-new equivalence tests.
func legacyDropStartupMockInfos(infos []models.MockMismatchMock, startupNames []string) []models.MockMismatchMock {
	if len(infos) == 0 || len(startupNames) == 0 {
		return infos
	}
	startup := make(map[string]struct{}, len(startupNames))
	for _, n := range startupNames {
		startup[n] = struct{}{}
	}
	out := make([]models.MockMismatchMock, 0, len(infos))
	for _, i := range infos {
		if _, isStartup := startup[i.Name]; isStartup {
			continue
		}
		out = append(out, i)
	}
	return out
}

func legacyWithoutStartupTraffic(a *carryOverAttribution, consumed []models.MockState, startupNames []string, running string) []models.MockState {
	drop := make(map[string]bool, len(startupNames))
	for _, n := range startupNames {
		drop[n] = true
	}
	for _, st := range a.bootBand(consumed, running) {
		drop[st.Name] = true
	}
	if len(drop) == 0 {
		return consumed
	}
	out := make([]models.MockState, 0, len(consumed))
	for _, st := range consumed {
		if !drop[st.Name] {
			out = append(out, st)
		}
	}
	return out
}

func TestDropStartupMockInfosSet_MatchesLegacySlicePath(t *testing.T) {
	cases := []struct {
		name         string
		infos        []models.MockMismatchMock
		startupNames []string
	}{
		{
			name:         "both_nil",
			infos:        nil,
			startupNames: nil,
		},
		{
			name:         "empty_infos_with_startup",
			infos:        []models.MockMismatchMock{},
			startupNames: []string{"boot-1", "boot-2"},
		},
		{
			name:         "nil_infos_with_startup",
			infos:        nil,
			startupNames: []string{"boot-1"},
		},
		{
			name: "nil_startup_preserves_infos",
			infos: []models.MockMismatchMock{
				{Name: "mock-1", Kind: "HTTP"},
				{Name: "mock-2", Kind: "Mongo"},
			},
			startupNames: nil,
		},
		{
			name: "all_filtered_returns_non_nil_empty_slice",
			infos: []models.MockMismatchMock{
				{Name: "boot-1", Kind: "HTTP"},
				{Name: "boot-2", Kind: "SQL"},
			},
			startupNames: []string{"boot-1", "boot-2", "boot-1"},
		},
		{
			name: "partial_filter_preserves_order_and_duplicates",
			infos: []models.MockMismatchMock{
				{Name: "boot-1", Kind: "HTTP"},
				{Name: "own-1", Kind: "HTTP"},
				{Name: "worker-1", Kind: "Redis"},
				{Name: "own-2", Kind: "Postgres"},
				{Name: "own-1", Kind: "HTTP"},
			},
			startupNames: []string{"boot-1", "worker-1", "unused-boot"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := legacyDropStartupMockInfos(tc.infos, tc.startupNames)
			gotSet := dropStartupMockInfosSet(tc.infos, buildStartupMockNameSet(tc.startupNames))
			gotSlice := dropStartupMockInfos(tc.infos, tc.startupNames)
			if !reflect.DeepEqual(gotSet, want) {
				t.Fatalf("dropStartupMockInfosSet = %#v, want %#v", gotSet, want)
			}
			if !reflect.DeepEqual(gotSlice, want) {
				t.Fatalf("dropStartupMockInfos = %#v, want %#v", gotSlice, want)
			}
		})
	}

	// Deterministic 200-case property check across varying startup/info shapes.
	rng := rand.New(rand.NewSource(42))
	kinds := []string{"HTTP", "Mongo", "SQL", "Redis", "gRPC"}
	for i := 0; i < 200; i++ {
		nStartup := rng.Intn(64)
		startupNames := make([]string, nStartup)
		for j := range startupNames {
			startupNames[j] = fmt.Sprintf("mock-%d", rng.Intn(40))
		}
		nInfos := rng.Intn(32)
		infos := make([]models.MockMismatchMock, nInfos)
		for j := range infos {
			infos[j] = models.MockMismatchMock{
				Name: fmt.Sprintf("mock-%d", rng.Intn(50)),
				Kind: kinds[rng.Intn(len(kinds))],
			}
		}
		want := legacyDropStartupMockInfos(infos, startupNames)
		got := dropStartupMockInfosSet(infos, buildStartupMockNameSet(startupNames))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("iter %d: got %#v, want %#v", i, got, want)
		}
	}
}

func TestWithoutStartupTrafficSet_MatchesLegacySlicePath(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	attr := &carryOverAttribution{
		bootEnd: t0.Add(2 * time.Second),
	}

	consumed := []models.MockState{
		{Name: "boot-explicit", Kind: models.HTTP, ReqTimestampMock: t0.Add(5 * time.Second).Format(time.RFC3339Nano)},
		{Name: "boot-band-only", Kind: models.HTTP, ReqTimestampMock: t0.Add(500 * time.Millisecond).Format(time.RFC3339Nano)},
		{Name: "own-1", Kind: models.HTTP, ReqTimestampMock: t0.Add(10 * time.Second).Format(time.RFC3339Nano)},
		{Name: "own-2", Kind: models.Postgres, ReqTimestampMock: t0.Add(11 * time.Second).Format(time.RFC3339Nano)},
	}
	cases := []struct {
		name         string
		attr         *carryOverAttribution
		consumed     []models.MockState
		startupNames []string
	}{
		{name: "nil_attr_empty_startup", attr: nil, consumed: consumed, startupNames: nil},
		{name: "nil_attr_with_startup", attr: nil, consumed: consumed, startupNames: []string{"boot-explicit"}},
		{name: "with_boot_band_and_startup", attr: attr, consumed: consumed, startupNames: []string{"boot-explicit", "unused"}},
		{name: "empty_consumed_with_startup", attr: attr, consumed: nil, startupNames: []string{"boot-explicit"}},
		{name: "empty_consumed_empty_startup", attr: nil, consumed: nil, startupNames: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := legacyWithoutStartupTraffic(tc.attr, tc.consumed, tc.startupNames, "test-1")
			gotSet := tc.attr.withoutStartupTrafficSet(tc.consumed, buildStartupMockNameSet(tc.startupNames), "test-1")
			gotSlice := tc.attr.withoutStartupTraffic(tc.consumed, tc.startupNames, "test-1")
			if !reflect.DeepEqual(gotSet, want) {
				t.Fatalf("withoutStartupTrafficSet = %#v, want %#v", gotSet, want)
			}
			if !reflect.DeepEqual(gotSlice, want) {
				t.Fatalf("withoutStartupTraffic = %#v, want %#v", gotSlice, want)
			}
		})
	}
}

func TestDropStartupMockInfosSet_AvoidsStartupMapAllocPerTest(t *testing.T) {
	const startupCount = 10000
	startupNames := make([]string, startupCount)
	for i := 0; i < startupCount; i++ {
		startupNames[i] = fmt.Sprintf("startup-mock-%05d", i)
	}
	infos := []models.MockMismatchMock{
		{Name: "startup-mock-00001", Kind: "HTTP"},
		{Name: "test-mock-1", Kind: "HTTP"},
		{Name: "startup-mock-09999", Kind: "SQL"},
		{Name: "test-mock-2", Kind: "SQL"},
		{Name: "test-mock-3", Kind: "Redis"},
	}

	startupSet := buildStartupMockNameSet(startupNames)
	want := legacyDropStartupMockInfos(infos, startupNames)
	got := dropStartupMockInfosSet(infos, startupSet)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("10k equivalence mismatch: got %#v, want %#v", got, want)
	}

	allocs := testing.AllocsPerRun(200, func() {
		res := dropStartupMockInfosSet(infos, startupSet)
		if len(res) != 3 {
			t.Fatalf("unexpected len %d", len(res))
		}
	})
	if allocs > 2 {
		t.Fatalf("dropStartupMockInfosSet allocated %.1f times per test with %d startup names, want <= 2", allocs, startupCount)
	}

	consumed := []models.MockState{
		{Name: "startup-mock-00001", Kind: models.HTTP},
		{Name: "test-mock-1", Kind: models.HTTP},
		{Name: "test-mock-2", Kind: models.Postgres},
	}
	var nilAttr *carryOverAttribution
	streamAllocs := testing.AllocsPerRun(200, func() {
		res := nilAttr.withoutStartupTrafficSet(consumed, startupSet, "test-1")
		if len(res) != 2 {
			t.Fatalf("unexpected stream len %d", len(res))
		}
	})
	if streamAllocs > 2 {
		t.Fatalf("withoutStartupTrafficSet allocated %.1f times per test with %d startup names, want <= 2", streamAllocs, startupCount)
	}
}

func BenchmarkDropStartupMockInfos_10kStartup(b *testing.B) {
	const startupCount = 10000
	startupNames := make([]string, startupCount)
	for i := 0; i < startupCount; i++ {
		startupNames[i] = fmt.Sprintf("startup-mock-%05d", i)
	}
	infos := []models.MockMismatchMock{
		{Name: "startup-mock-00001", Kind: "HTTP"},
		{Name: "test-mock-1", Kind: "HTTP"},
		{Name: "startup-mock-09999", Kind: "SQL"},
		{Name: "test-mock-2", Kind: "SQL"},
		{Name: "test-mock-3", Kind: "Redis"},
	}
	startupSet := buildStartupMockNameSet(startupNames)

	b.Run("legacy_rebuild_map_per_test", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = legacyDropStartupMockInfos(infos, startupNames)
		}
	})
	b.Run("prebuilt_set_per_test_set", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = dropStartupMockInfosSet(infos, startupSet)
		}
	})
}
