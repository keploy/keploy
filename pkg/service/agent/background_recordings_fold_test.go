package agent

import (
	"fmt"
	"slices"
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
