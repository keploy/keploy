package agent

import (
	"fmt"
	"runtime"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestCompactTestWorkerScope_Parity(t *testing.T) {
	if s := compactTestWorkerScope(nil); s != nil || s.len() != 0 {
		t.Fatalf("nil entries: got %v len=%d, want nil len=0", s, s.len())
	}

	entries := []models.MockEntry{
		{Name: "boot-1", Kind: "PostgresV3", Reason: "startup"},
		{Name: "", Place: "test-1"},
		{Name: "cur-1", Place: "test-1", Rule: models.CuratedBackgroundRule},
		{Name: "rule-1", Place: "test-2", Reason: models.WorkerRuleReason("jwks"), Rule: models.CuratedBackgroundRule},
		{Name: "tail-1", Place: "test-1"},
	}
	s := compactTestWorkerScope(entries)
	if s.len() != len(entries) {
		t.Fatalf("len=%d, want %d", s.len(), len(entries))
	}
	for i, e := range entries {
		if got := s.nameAt(i); got != e.Name {
			t.Fatalf("entry %d name=%q, want %q", i, got, e.Name)
		}
		if got := s.placeAt(i); got != e.Place {
			t.Fatalf("entry %d place=%q, want %q", i, got, e.Place)
		}
		wantCurated := e.Name != "" && !models.IsWorkerRuleEntry(e) && models.IsCuratedBackgroundEntry(e)
		wantRule := e.Name != "" && models.IsWorkerRuleEntry(e)
		if got := (s.flagsAt(i)&workerEntryCurated != 0); got != wantCurated {
			t.Fatalf("entry %d curated=%v, want %v", i, got, wantCurated)
		}
		if got := (s.flagsAt(i)&workerEntryRule != 0); got != wantRule {
			t.Fatalf("entry %d rule=%v, want %v", i, got, wantRule)
		}
	}
	if len(s.placeNames) != 2 {
		t.Fatalf("deduplicated placeNames=%v, want 2 unique places", s.placeNames)
	}

	// Start-only plain workers allocate neither placeIdx nor flags.
	startOnly := compactTestWorkerScope([]models.MockEntry{
		{Name: "s-1", Kind: "PostgresV3"},
		{Name: "s-2", Kind: "PostgresV3"},
	})
	if startOnly.placeIdx != nil || startOnly.flags != nil {
		t.Fatalf("start-only plain workers must keep placeIdx=%v flags=%v nil", startOnly.placeIdx, startOnly.flags)
	}
}

func TestCompactTestWorkerScope_30kLiveHeap(t *testing.T) {
	const count = 30000
	buildEntries := func() []models.MockEntry {
		out := make([]models.MockEntry, count)
		for i := range out {
			out[i] = models.MockEntry{
				Name:             fmt.Sprintf("mock-%05d", i),
				Kind:             "PostgresV3",
				Timestamp:        1766900000 + int64(i),
				ReqTimestampMock: "2026-12-28T04:00:00Z",
				ResTimestampMock: "2026-12-28T04:00:00.001Z",
				Start:            "2026-12-28T04:00:00Z",
				Key:              "pool-default",
				Place:            fmt.Sprintf("test-%02d", i%10),
				Reason:           "recorded outside open test window",
			}
		}
		return out
	}

	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	scope := compactTestWorkerScope(buildEntries())

	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)

	var liveBytes int64
	if after.HeapAlloc > before.HeapAlloc {
		liveBytes = int64(after.HeapAlloc - before.HeapAlloc)
	}
	t.Logf("30,000 compact worker entries live HeapAlloc delta: %.2f MB (len=%d, places=%d, names=%d B)",
		float64(liveBytes)/(1024*1024), scope.len(), len(scope.placeNames), len(scope.names))
	if scope.len() != count || scope.nameAt(0) != "mock-00000" || scope.nameAt(count-1) != "mock-29999" {
		t.Fatalf("compact scope content mismatch")
	}
	// Replacing []models.MockEntry (~8.94 MB at 30k) must stay well under 2 MB live.
	if liveBytes > 2*1024*1024 {
		t.Fatalf("compactTestWorkerScope live heap = %.2f MB (> 2.00 MB limit)", float64(liveBytes)/(1024*1024))
	}
	runtime.KeepAlive(scope)
}
