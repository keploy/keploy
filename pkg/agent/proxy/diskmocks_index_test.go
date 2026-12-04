package proxy

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestDiskMocksCompactAndSegmentedIndexParity(t *testing.T) {
	const total = 4000
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	makeMock := func(i int) *models.Mock {
		// Out-of-order timestamps + duplicate-timestamp pairs + one large spilled HTTP body.
		ts := base.Add(time.Duration((total-1-i)/2) * 10 * time.Millisecond)
		body := fmt.Sprintf("body-%04d", i)
		if i == 100 {
			body = strings.Repeat("x", responseSpillMinBytes+256)
		}
		return &models.Mock{
			Version: "api.keploy.io/v1beta2",
			Name:    fmt.Sprintf("m-%05d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(5 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc.internal/item/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}

	legacy, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("legacy NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = legacy.Close() }()

	flat, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("flat NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = flat.Close() }()
	flat.SetIndexBudget(16 << 20) // plenty of room -> flat compact index

	segmented, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("segmented NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = segmented.Close() }()
	// Tight 128 KiB index budget forces multi-run time segmentation onto disk!
	segmented.SetIndexBudget(128 << 10)

	for i := 0; i < total; i++ {
		m := makeMock(i)
		if err := legacy.Add(m.DeepCopy()); err != nil {
			t.Fatalf("legacy.Add(%d): %v", i, err)
		}
		if err := flat.Add(m.DeepCopy()); err != nil {
			t.Fatalf("flat.Add(%d): %v", i, err)
		}
		if err := segmented.Add(m.DeepCopy()); err != nil {
			t.Fatalf("segmented.Add(%d): %v", i, err)
		}
	}
	legacy.Finalize()
	flat.Finalize()
	segmented.Finalize()

	if flat.IndexSegmented() {
		t.Fatalf("flat index unexpectedly segmented (indexBytes=%d)", flat.IndexBytes())
	}
	if !segmented.IndexSegmented() {
		t.Fatalf("segmented index did not spill to disk under 128KiB budget (compactIndexBytes=%d)", segmented.CompactIndexBytes())
	}
	if segmented.CompactIndexBytes() > 160<<10 {
		t.Fatalf("segmented CompactIndexBytes=%d exceeded 128KiB budget (+header slack)", segmented.CompactIndexBytes())
	}
	if flat.CompactIndexBytes() >= legacy.CompactIndexBytes() {
		t.Fatalf("compact flat CompactIndexBytes=%d should be smaller than legacy=%d", flat.CompactIndexBytes(), legacy.CompactIndexBytes())
	}
	if est := segmented.EstimatedDecodedBytes(); est < int64(total)*3072 {
		t.Fatalf("EstimatedDecodedBytes=%d, want >= %d (~3KB/mock)", est, int64(total)*3072)
	}
	if segmented.Len() != total || flat.Len() != total {
		t.Fatalf("Len mismatch: legacy=%d flat=%d seg=%d", legacy.Len(), flat.Len(), segmented.Len())
	}
	if segmented.SpilledResponses() != 1 || flat.SpilledResponses() != 1 {
		t.Fatalf("SpilledResponses: flat=%d seg=%d want 1", flat.SpilledResponses(), segmented.SpilledResponses())
	}
	if !segmented.EarliestReqTs().Equal(legacy.EarliestReqTs()) || !flat.EarliestReqTs().Equal(legacy.EarliestReqTs()) {
		t.Fatalf("EarliestReqTs mismatch: legacy=%v flat=%v seg=%v", legacy.EarliestReqTs(), flat.EarliestReqTs(), segmented.EarliestReqTs())
	}
	if segmented.CountByKind(models.HTTP) != total {
		t.Fatalf("CountByKind(HTTP) = %d, want %d", segmented.CountByKind(models.HTTP), total)
	}

	assertSameNames := func(label string, a, b []*models.Mock) {
		t.Helper()
		if len(a) != len(b) {
			t.Fatalf("%s len mismatch: got %d, want %d", label, len(b), len(a))
		}
		for i := range a {
			if a[i].Name != b[i].Name {
				t.Fatalf("%s[%d] name=%q, want %q", label, i, b[i].Name, a[i].Name)
			}
		}
	}

	// 1. LoadWindow parity
	wStart := base.Add(500 * 10 * time.Millisecond)
	wEnd := base.Add(525 * 10 * time.Millisecond)
	lw, err := legacy.LoadWindow(wStart, wEnd)
	if err != nil {
		t.Fatalf("legacy.LoadWindow: %v", err)
	}
	fw, err := flat.LoadWindow(wStart, wEnd)
	if err != nil {
		t.Fatalf("flat.LoadWindow: %v", err)
	}
	sw, err := segmented.LoadWindow(wStart, wEnd)
	if err != nil {
		t.Fatalf("segmented.LoadWindow: %v", err)
	}
	assertSameNames("LoadWindow(flat)", lw, fw)
	assertSameNames("LoadWindow(segmented)", lw, sw)

	// 2. LoadBefore parity (twice to cover beforeCache hit path)
	cut := base.Add(200 * 10 * time.Millisecond)
	lb, err := legacy.LoadBefore(cut)
	if err != nil {
		t.Fatalf("legacy.LoadBefore: %v", err)
	}
	for pass := 0; pass < 2; pass++ {
		fb, err := flat.LoadBefore(cut)
		if err != nil {
			t.Fatalf("flat.LoadBefore pass %d: %v", pass, err)
		}
		sb, err := segmented.LoadBefore(cut)
		if err != nil {
			t.Fatalf("segmented.LoadBefore pass %d: %v", pass, err)
		}
		assertSameNames(fmt.Sprintf("LoadBefore(flat,%d)", pass), lb, fb)
		assertSameNames(fmt.Sprintf("LoadBefore(seg,%d)", pass), lb, sb)
	}

	// 3. LoadByNames parity (including spilled response & missing name)
	wantNames := []string{"m-00000", "m-00100", "m-01999", "m-03999", "does-not-exist"}
	ln, err := legacy.LoadByNames(wantNames)
	if err != nil {
		t.Fatalf("legacy.LoadByNames: %v", err)
	}
	fn, err := flat.LoadByNames(wantNames)
	if err != nil {
		t.Fatalf("flat.LoadByNames: %v", err)
	}
	sn, err := segmented.LoadByNames(wantNames)
	if err != nil {
		t.Fatalf("segmented.LoadByNames: %v", err)
	}
	assertSameNames("LoadByNames(flat)", ln, fn)
	assertSameNames("LoadByNames(segmented)", ln, sn)
	// Hydrate spilled response on segmented copy to verify spilledMeta survived.
	if err := sn[1].HydrateResponse(); err != nil {
		t.Fatalf("segmented HydrateResponse: %v", err)
	}
	if len(sn[1].Spec.HTTPResp.Body) != responseSpillMinBytes+256 {
		t.Fatalf("hydrated body len = %d, want %d", len(sn[1].Spec.HTTPResp.Body), responseSpillMinBytes+256)
	}

	// 4. StreamRecorded parity
	var ls, fs, ss []*models.Mock
	_ = legacy.StreamRecorded(func(m *models.Mock) bool { ls = append(ls, m); return true })
	_ = flat.StreamRecorded(func(m *models.Mock) bool { fs = append(fs, m); return true })
	_ = segmented.StreamRecorded(func(m *models.Mock) bool { ss = append(ss, m); return true })
	assertSameNames("StreamRecorded(flat)", ls, fs)
	assertSameNames("StreamRecorded(segmented)", ls, ss)

	// 5. RangeTimes parity
	legTimes := map[string]time.Time{}
	_ = legacy.RangeTimes(func(name string, place time.Time, _ bool, _ string) bool { legTimes[name] = place; return true })
	segTimes := map[string]time.Time{}
	_ = segmented.RangeTimes(func(name string, place time.Time, _ bool, _ string) bool { segTimes[name] = place; return true })
	if len(segTimes) != len(legTimes) {
		t.Fatalf("RangeTimes count: seg=%d legacy=%d", len(segTimes), len(legTimes))
	}
	for k, v := range legTimes {
		if !segTimes[k].Equal(v) {
			t.Fatalf("RangeTimes[%s]: seg=%v legacy=%v", k, segTimes[k], v)
		}
	}

	// 6. ShrinkCaches clears segment cache cleanly without breaking reads.
	segmented.ShrinkCaches()
	sn2, err := segmented.LoadByNames([]string{"m-00100"})
	if err != nil || len(sn2) != 1 || sn2[0].Name != "m-00100" {
		t.Fatalf("LoadByNames after ShrinkCaches failed: len=%d err=%v", len(sn2), err)
	}
	if segmented.DiskLoads() == 0 {
		t.Fatal("DiskLoads() expected > 0")
	}

	// 7. Duplicate-name RangeTimes parity: re-adding an existing mock name with
	// an EARLIER placeTsNano must resolve to the latest Add (higher off), not the
	// higher placeTsNano, in both flat compact and segmented modes.
	dupLater := makeMock(5)
	dupLater.Name = "dup-target"
	dupLater.Spec.ReqTimestampMock = base.Add(90 * time.Second)
	dupLater.Spec.ResTimestampMock = base.Add(90*time.Second + time.Millisecond)

	dupEarlier := makeMock(6)
	dupEarlier.Name = "dup-target"
	dupEarlier.Spec.ReqTimestampMock = base.Add(5 * time.Second)
	dupEarlier.Spec.ResTimestampMock = base.Add(5*time.Second + time.Millisecond)

	for _, store := range []*DiskMocks{legacy, flat, segmented} {
		if err := store.Add(dupLater.DeepCopy()); err != nil {
			t.Fatalf("Add dupLater: %v", err)
		}
		if err := store.Add(dupEarlier.DeepCopy()); err != nil {
			t.Fatalf("Add dupEarlier: %v", err)
		}
	}
	// Do NOT call Finalize explicitly before RangeTimes to also prove unfinalized
	// stores finalize cleanly before RangeTimes!
	var legDup, flatDup, segDup time.Time
	_ = legacy.RangeTimes(func(name string, place time.Time, _ bool, _ string) bool {
		if name == "dup-target" {
			legDup = place
		}
		return true
	})
	_ = flat.RangeTimes(func(name string, place time.Time, _ bool, _ string) bool {
		if name == "dup-target" {
			flatDup = place
		}
		return true
	})
	_ = segmented.RangeTimes(func(name string, place time.Time, _ bool, _ string) bool {
		if name == "dup-target" {
			segDup = place
		}
		return true
	})
	if !flatDup.Equal(legDup) || !segDup.Equal(legDup) || !legDup.Equal(dupEarlier.Spec.ReqTimestampMock) {
		t.Fatalf("dup-target RangeTimes mismatch: legacy=%v flat=%v seg=%v want=%v",
			legDup, flatDup, segDup, dupEarlier.Spec.ReqTimestampMock)
	}
}
