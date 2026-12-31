package agent

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestStreamRecordedMerged_TinyDiskFoldTieBreakParity verifies that folding
// tiny secondary DiskMocks (<= 64 mocks) before and after a large DiskMocks
// emits the exact same sequence (including equal-timestamp tie-breaking:
// resident -> earlier disk -> large disk -> later disk) and skips empty disks.
func TestStreamRecordedMerged_TinyDiskFoldTieBreakParity(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mk := func(name string, ms int) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.Mongo,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(time.Duration(ms) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(ms)*time.Millisecond + 10*time.Microsecond),
			},
		}
	}

	res := [][]*models.Mock{{
		mk("res-t0", 0),
		mk("res-t50", 50),
		mk("res-t200", 200),
	}}

	emptyDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks empty: %v", err)
	}
	t.Cleanup(func() { _ = emptyDisk.Close() })

	earlyTiny, err := proxyPkg.NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks earlyTiny: %v", err)
	}
	t.Cleanup(func() { _ = earlyTiny.Close() })
	for _, m := range []*models.Mock{mk("early-t0", 0), mk("early-t50", 50), mk("early-t120", 120)} {
		if err := earlyTiny.Add(m); err != nil {
			t.Fatalf("earlyTiny.Add: %v", err)
		}
	}

	largeDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks largeDisk: %v", err)
	}
	t.Cleanup(func() { _ = largeDisk.Close() })
	// 80 mocks (> tinyDiskFoldLimit=64) with timestamps 0..79ms, plus 120ms and 200ms.
	for i := 0; i < 80; i++ {
		if err := largeDisk.Add(mk(fmt.Sprintf("large-t%d", i), i)); err != nil {
			t.Fatalf("largeDisk.Add %d: %v", i, err)
		}
	}
	for _, ms := range []int{120, 200} {
		if err := largeDisk.Add(mk(fmt.Sprintf("large-t%d", ms), ms)); err != nil {
			t.Fatalf("largeDisk.Add %d: %v", ms, err)
		}
	}

	lateTiny, err := proxyPkg.NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks lateTiny: %v", err)
	}
	t.Cleanup(func() { _ = lateTiny.Close() })
	for _, m := range []*models.Mock{mk("late-t0", 0), mk("late-t50", 50), mk("late-t200", 200), mk("late-t250", 250)} {
		if err := lateTiny.Add(m); err != nil {
			t.Fatalf("lateTiny.Add: %v", err)
		}
	}

	var got []string
	err = streamRecordedMerged(res, []*proxyPkg.DiskMocks{emptyDisk, earlyTiny, largeDisk, lateTiny}, func(m *models.Mock) bool {
		got = append(got, m.Name)
		return true
	})
	if err != nil {
		t.Fatalf("streamRecordedMerged: %v", err)
	}

	// Build expected reference order via stable timestamp sort over
	// [resident, earlyTiny, largeDisk, lateTiny].
	type rec struct {
		name string
		ts   int
	}
	var wantRecs []rec
	wantRecs = append(wantRecs, rec{"res-t0", 0}, rec{"res-t50", 50}, rec{"res-t200", 200})
	wantRecs = append(wantRecs, rec{"early-t0", 0}, rec{"early-t50", 50}, rec{"early-t120", 120})
	for i := 0; i < 80; i++ {
		wantRecs = append(wantRecs, rec{fmt.Sprintf("large-t%d", i), i})
	}
	wantRecs = append(wantRecs, rec{"large-t120", 120}, rec{"large-t200", 200})
	wantRecs = append(wantRecs, rec{"late-t0", 0}, rec{"late-t50", 50}, rec{"late-t200", 200}, rec{"late-t250", 250})
	slices.SortStableFunc(wantRecs, func(a, b rec) int {
		if a.ts < b.ts {
			return -1
		}
		if a.ts > b.ts {
			return 1
		}
		return 0
	})
	want := make([]string, len(wantRecs))
	for i, r := range wantRecs {
		want[i] = r.name
	}

	if !slices.Equal(got, want) {
		t.Fatalf("merged order mismatch:\ngot (%d):  %v\nwant (%d): %v", len(got), got, len(want), want)
	}
}

// TestStreamRecordedMerged_60x4MiBPostgresDiskDoesNotFoldIntoRAM verifies
// that a secondary DiskMocks holding <= 64 large recordings (60 x 4 MiB =
// ~240 MiB decoded, well over the 8 MiB EstimatedDecodedBytes fold cap) falls
// back to the streaming merge instead of folding all 60 decoded mocks into
// RAM at once, while preserving exact timestamp order.
func TestStreamRecordedMerged_60x4MiBPostgresDiskDoesNotFoldIntoRAM(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	// Store A: 80 small mocks (> 64 count cap).
	smallDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks smallDisk: %v", err)
	}
	t.Cleanup(func() { _ = smallDisk.Close() })
	for i := 0; i < 80; i++ {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("small-%03d", i),
			Kind:    models.Postgres,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(time.Duration(i*10) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i*10)*time.Millisecond + time.Microsecond),
			},
		}
		if err := smallDisk.Add(m); err != nil {
			t.Fatalf("smallDisk.Add %d: %v", i, err)
		}
	}

	// Store B: 60 PostgreSQL recordings of 4 MiB each (count 60 <= 64, but
	// EstimatedDecodedBytes >> 8 MiB).
	bigDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks bigDisk: %v", err)
	}
	t.Cleanup(func() { _ = bigDisk.Close() })
	func() {
		bigPayload := strings.Repeat("P", 4<<20)
		for i := 0; i < 60; i++ {
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("pg4m-%02d", i),
				Kind:    models.Postgres,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: models.String, Data: bigPayload}},
					}},
					ReqTimestampMock: base.Add(time.Duration(i*10+5) * time.Millisecond),
					ResTimestampMock: base.Add(time.Duration(i*10+5)*time.Millisecond + time.Microsecond),
				},
			}
			if err := bigDisk.Add(m); err != nil {
				t.Fatalf("bigDisk.Add %d: %v", i, err)
			}
		}
	}()
	if est := bigDisk.EstimatedDecodedBytes(); est <= 8<<20 {
		t.Fatalf("bigDisk.EstimatedDecodedBytes() = %d, want > %d", est, 8<<20)
	}

	runtime.GC()
	var before, cur runtime.MemStats
	runtime.ReadMemStats(&before)
	peakAlloc := before.HeapAlloc
	peakInuse := before.HeapInuse

	var visited int
	var prevTS time.Time
	err = streamRecordedMerged(nil, []*proxyPkg.DiskMocks{smallDisk, bigDisk}, func(m *models.Mock) bool {
		visited++
		if !prevTS.IsZero() && m.Spec.ReqTimestampMock.Before(prevTS) {
			t.Errorf("out-of-order mock %s at %v < %v", m.Name, m.Spec.ReqTimestampMock, prevTS)
			return false
		}
		prevTS = m.Spec.ReqTimestampMock
		if visited%10 == 0 {
			runtime.GC()
			runtime.ReadMemStats(&cur)
			if cur.HeapAlloc > peakAlloc {
				peakAlloc = cur.HeapAlloc
			}
			if cur.HeapInuse > peakInuse {
				peakInuse = cur.HeapInuse
			}
		}
		return true
	})
	if err != nil {
		t.Fatalf("streamRecordedMerged 60x4MiB: %v", err)
	}
	if visited != 140 {
		t.Fatalf("visited = %d, want 140", visited)
	}
	deltaAllocMB := float64(int64(peakAlloc)-int64(before.HeapAlloc)) / (1024 * 1024)
	if deltaAllocMB < 0 {
		deltaAllocMB = 0
	}
	t.Logf("DISK_FOLD_60X4MIB visited=%d bigDiskEstMB=%.1f beforeHeapAllocMB=%.1f peakHeapAllocMB=%.1f deltaHeapAllocMB=%.1f peakHeapInuseMB=%.1f",
		visited,
		float64(bigDisk.EstimatedDecodedBytes())/(1024*1024),
		float64(before.HeapAlloc)/(1024*1024),
		float64(peakAlloc)/(1024*1024),
		deltaAllocMB,
		float64(peakInuse)/(1024*1024))
	// Without the 8 MiB EstimatedDecodedBytes cap, all 60 x 4 MiB recordings
	// would be folded into RAM simultaneously (> 240 MiB live HeapAlloc).
	// Streaming one at a time keeps live HeapAlloc delta well below 96 MiB.
	if deltaAllocMB > 96.0 {
		t.Fatalf("60x4MiB streamRecordedMerged deltaHeapAllocMB = %.1f MiB, want <= 96 MiB (must not fold >8 MiB disk into RAM)", deltaAllocMB)
	}
}
