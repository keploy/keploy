package proxy

import (
	"fmt"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestCompactStructSizesPointerFree(t *testing.T) {
	if got := unsafe.Sizeof(compactEntry{}); got != compactEntryDiskBytes {
		t.Fatalf("unsafe.Sizeof(compactEntry{}) = %d, want %d (must stay 64 B with zero padding)", got, compactEntryDiskBytes)
	}
	if got := unsafe.Sizeof(keySlot{}); got != keySlotDiskBytes {
		t.Fatalf("unsafe.Sizeof(keySlot{}) = %d, want %d (must stay 16 B)", got, keySlotDiskBytes)
	}
}

func TestDiskMocksCompactProvenMapsAndKeyIndexParity(t *testing.T) {
	const total = 1500
	base := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)

	// Register deterministic request keys for a synthetic kind so RangeKeys
	// is exercised regardless of which protocol packages are imported.
	const testKeyKind models.Kind = "COMPACT_KEY_TEST"
	models.RegisterRequestKeys(testKeyKind, func(m *models.Mock) []string {
		if m == nil || m.Spec.Metadata == nil {
			return nil
		}
		k := m.Spec.Metadata["rk"]
		if k == "" {
			return nil
		}
		return []string{k, "group:" + m.Spec.Metadata["grp"]}
	})

	makeMock := func(i int) *models.Mock {
		ts := base.Add(time.Duration(total-i) * 5 * time.Millisecond)
		kind := testKeyKind
		if i%7 == 0 {
			kind = models.DNS // IsProtocolPhase() == true
		} else if i%3 == 0 {
			kind = models.HTTP
		}
		clock := ""
		if i%2 == 0 {
			clock = fmt.Sprintf("clk-%d", i%4)
		}
		meta := map[string]string{
			"type":                     "mocks",
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			"rk":                       fmt.Sprintf("k-%03d", i%37),
			"grp":                      fmt.Sprintf("g-%d", i%5),
		}
		m := &models.Mock{
			Version: "api.keploy.io/v1beta2",
			Name:    fmt.Sprintf("mk-%05d", i),
			Kind:    kind,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(2 * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		if clock != "" {
			m.Origin = &models.Origin{Clock: clock}
		}
		if kind == models.HTTP {
			m.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/p/%d", i%17)}
			m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "ok"}
		}
		return m
	}

	windowExtractor := func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil {
			return nil, false, 0
		}
		pinned := m.Spec.Metadata["grp"] == "g-0"
		keys := []string{
			"fine:" + m.Spec.Metadata["rk"],
			"coarse:" + m.Spec.Metadata["grp"],
		}
		return keys, pinned, uint8(len(m.Name) & 0xff)
	}

	legacy, err := NewDiskMocksWithBudget(zap.NewNop(), 512<<10)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = legacy.Close() }()

	flat, err := NewDiskMocksWithBudget(zap.NewNop(), 512<<10)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = flat.Close() }()
	flat.SetIndexBudget(16 << 20)
	flat.SetWindowKeyExtractor(windowExtractor)

	segmented, err := NewDiskMocksWithBudget(zap.NewNop(), 512<<10)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = segmented.Close() }()
	segmented.SetIndexBudget(64 << 10) // forces BOTH segment spill AND key-index bucket spill!
	segmented.SetWindowKeyExtractor(windowExtractor)

	for i := 0; i < total; i++ {
		m := makeMock(i)
		for _, s := range []*DiskMocks{legacy, flat, segmented} {
			if err := s.Add(m.DeepCopy()); err != nil {
				t.Fatalf("Add(%d): %v", i, err)
			}
		}
	}
	for _, s := range []*DiskMocks{legacy, flat, segmented} {
		s.Finalize()
	}

	if !segmented.IndexSegmented() {
		t.Fatalf("expected segmented time index under 64 KiB budget")
	}
	if !segmented.compact.keyIndex.segmented {
		t.Fatalf("expected segmented disk-bucketed key index under 64 KiB budget")
	}
	// Verify zero legacy auxiliary Go maps allocated on compact stores.
	for name, s := range map[string]*DiskMocks{"flat": flat, "segmented": segmented} {
		if s.byKind != nil || s.kindOf != nil || s.phase != nil || s.clockOf != nil || s.byKey != nil {
			t.Fatalf("%s compact store allocated legacy auxiliary maps (byKind=%v kindOf=%v phase=%v clockOf=%v byKey=%v)",
				name, s.byKind != nil, s.kindOf != nil, s.phase != nil, s.clockOf != nil, s.byKey != nil)
		}
		if s.IndexBytes() != s.CompactIndexBytes() {
			t.Fatalf("%s IndexBytes(%d) != CompactIndexBytes(%d)", name, s.IndexBytes(), s.CompactIndexBytes())
		}
	}

	// 1. RangeTimes parity (place, protocolPhase, clock) across legacy/flat/segmented.
	type rtRec struct {
		place time.Time
		phase bool
		clock string
	}
	collectTimes := func(s *DiskMocks) map[string]rtRec {
		out := make(map[string]rtRec, total)
		if err := s.RangeTimes(func(name string, place time.Time, phase bool, clock string) bool {
			out[name] = rtRec{place: place, phase: phase, clock: clock}
			return true
		}); err != nil {
			t.Fatalf("RangeTimes: %v", err)
		}
		return out
	}
	legT, flatT, segT := collectTimes(legacy), collectTimes(flat), collectTimes(segmented)
	if len(flatT) != len(legT) || len(segT) != len(legT) {
		t.Fatalf("RangeTimes len mismatch: leg=%d flat=%d seg=%d", len(legT), len(flatT), len(segT))
	}
	for k, want := range legT {
		if got := flatT[k]; !got.place.Equal(want.place) || got.phase != want.phase || got.clock != want.clock {
			t.Fatalf("flat RangeTimes[%s] = %+v, want %+v", k, got, want)
		}
		if got := segT[k]; !got.place.Equal(want.place) || got.phase != want.phase || got.clock != want.clock {
			t.Fatalf("seg RangeTimes[%s] = %+v, want %+v", k, got, want)
		}
	}

	// 2. RangeKind parity (exact order + set).
	collectKind := func(s *DiskMocks, kind models.Kind) []string {
		var out []string
		if err := s.RangeKind(kind, func(name string, _ func() (*models.Mock, error)) bool {
			out = append(out, name)
			return true
		}); err != nil {
			t.Fatalf("RangeKind(%s): %v", kind, err)
		}
		return out
	}
	for _, kind := range []models.Kind{testKeyKind, models.HTTP, models.MySQL} {
		lk, fk, sk := collectKind(legacy, kind), collectKind(flat, kind), collectKind(segmented, kind)
		if fmt.Sprint(fk) != fmt.Sprint(lk) {
			t.Fatalf("flat RangeKind(%s) len=%d != legacy len=%d", kind, len(fk), len(lk))
		}
		if fmt.Sprint(sk) != fmt.Sprint(lk) {
			t.Fatalf("seg RangeKind(%s) len=%d != legacy len=%d", kind, len(sk), len(lk))
		}
	}

	// 3. RangeKeys parity (exact order + set).
	collectKeys := func(s *DiskMocks, keys []string) []string {
		var out []string
		if err := s.RangeKeys(testKeyKind, keys, func(name string, _ func() (*models.Mock, error)) bool {
			out = append(out, name)
			return true
		}); err != nil {
			t.Fatalf("RangeKeys: %v", err)
		}
		return out
	}
	probeKeys := []string{"k-001", "k-013", "group:g-2", "nonexistent"}
	lKeys, fKeys, sKeys := collectKeys(legacy, probeKeys), collectKeys(flat, probeKeys), collectKeys(segmented, probeKeys)
	if len(lKeys) == 0 {
		t.Fatal("expected non-empty RangeKeys result")
	}
	if fmt.Sprint(fKeys) != fmt.Sprint(lKeys) {
		t.Fatalf("flat RangeKeys mismatch: got %d want %d", len(fKeys), len(lKeys))
	}
	if fmt.Sprint(sKeys) != fmt.Sprint(lKeys) {
		t.Fatalf("seg RangeKeys mismatch: got %d want %d", len(sKeys), len(lKeys))
	}

	// 4. WindowKeySummary, LoadWindowKeyMocks, StreamWindowKeyMocks (with early stop),
	// LoadPinnedMocks, and LoadGlobalRange parity between flat and segmented.
	for _, wk := range []string{"fine:k-005", "coarse:g-3", "missing-key"} {
		fs, err := flat.WindowKeySummary(wk)
		if err != nil {
			t.Fatalf("flat.WindowKeySummary(%s): %v", wk, err)
		}
		ss, err := segmented.WindowKeySummary(wk)
		if err != nil {
			t.Fatalf("seg.WindowKeySummary(%s): %v", wk, err)
		}
		if fs != ss {
			t.Fatalf("WindowKeySummary(%s): flat=%+v seg=%+v", wk, fs, ss)
		}
		fm, err := flat.LoadWindowKeyMocks(wk)
		if err != nil {
			t.Fatalf("flat.LoadWindowKeyMocks(%s): %v", wk, err)
		}
		sm, err := segmented.LoadWindowKeyMocks(wk)
		if err != nil {
			t.Fatalf("seg.LoadWindowKeyMocks(%s): %v", wk, err)
		}
		if len(fm) != fs.TotalCount || len(sm) != ss.TotalCount {
			t.Fatalf("LoadWindowKeyMocks(%s) count mismatch: summary=%d flat=%d seg=%d", wk, fs.TotalCount, len(fm), len(sm))
		}
		for i := range fm {
			if fm[i].Name != sm[i].Name {
				t.Fatalf("LoadWindowKeyMocks(%s)[%d]: flat=%q seg=%q", wk, i, fm[i].Name, sm[i].Name)
			}
		}
	}

	// StreamWindowKeyMocks chunked + early stop.
	var chunks, streamed int
	if err := segmented.StreamWindowKeyMocks("coarse:g-3", 25, func(chunk []*models.Mock) bool {
		chunks++
		streamed += len(chunk)
		return chunks < 2
	}); err != nil {
		t.Fatalf("StreamWindowKeyMocks: %v", err)
	}
	if chunks != 2 || streamed != 50 {
		t.Fatalf("StreamWindowKeyMocks early stop: chunks=%d streamed=%d, want 2/50", chunks, streamed)
	}

	// LoadPinnedMocks parity.
	fp, err := flat.LoadPinnedMocks()
	if err != nil {
		t.Fatalf("flat.LoadPinnedMocks: %v", err)
	}
	sp, err := segmented.LoadPinnedMocks()
	if err != nil {
		t.Fatalf("seg.LoadPinnedMocks: %v", err)
	}
	if len(fp) != total/5 || len(sp) != len(fp) {
		t.Fatalf("LoadPinnedMocks len: flat=%d seg=%d want=%d", len(fp), len(sp), total/5)
	}
	for i := range fp {
		if fp[i].Name != sp[i].Name {
			t.Fatalf("LoadPinnedMocks[%d]: flat=%q seg=%q", i, fp[i].Name, sp[i].Name)
		}
	}

	// LoadGlobalRange parity.
	fr, err := flat.LoadGlobalRange(100, 175)
	if err != nil {
		t.Fatalf("flat.LoadGlobalRange: %v", err)
	}
	sr, err := segmented.LoadGlobalRange(100, 175)
	if err != nil {
		t.Fatalf("seg.LoadGlobalRange: %v", err)
	}
	if len(fr) != 75 || len(sr) != 75 {
		t.Fatalf("LoadGlobalRange len: flat=%d seg=%d want 75", len(fr), len(sr))
	}
	for i := range fr {
		if fr[i].Name != sr[i].Name {
			t.Fatalf("LoadGlobalRange[%d]: flat=%q seg=%q", i, fr[i].Name, sr[i].Name)
		}
	}

	// 5. Re-adding a mock name after Finalize (unseal path) switching kind,
	// clock, protocolPhase, and keys must stay 100% identical to legacy.
	reAdd := makeMock(14) // originally DNS (protocolPhase=true), clock="clk-2"
	reAdd.Kind = models.HTTP
	reAdd.Origin = nil
	reAdd.Spec.Metadata["rk"] = "k-readded"
	reAdd.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/readded"}
	reAdd.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "readded"}
	for _, s := range []*DiskMocks{legacy, flat, segmented} {
		if err := s.Add(reAdd.DeepCopy()); err != nil {
			t.Fatalf("re-Add after Finalize: %v", err)
		}
		s.Finalize()
	}
	legT2, flatT2, segT2 := collectTimes(legacy), collectTimes(flat), collectTimes(segmented)
	if flatT2[reAdd.Name] != legT2[reAdd.Name] || segT2[reAdd.Name] != legT2[reAdd.Name] {
		t.Fatalf("re-Add RangeTimes mismatch: leg=%+v flat=%+v seg=%+v", legT2[reAdd.Name], flatT2[reAdd.Name], segT2[reAdd.Name])
	}
	for _, kind := range []models.Kind{testKeyKind, models.HTTP} {
		lk, fk, sk := collectKind(legacy, kind), collectKind(flat, kind), collectKind(segmented, kind)
		if fmt.Sprint(fk) != fmt.Sprint(lk) || fmt.Sprint(sk) != fmt.Sprint(lk) {
			t.Fatalf("re-Add RangeKind(%s) mismatch: leg=%d flat=%d seg=%d", kind, len(lk), len(fk), len(sk))
		}
	}
	segmented.ShrinkCaches()
	ssAfter, err := segmented.WindowKeySummary("fine:k-readded")
	if err != nil || ssAfter.TotalCount != 1 {
		t.Fatalf("WindowKeySummary after re-Add + ShrinkCaches = (%+v, %v), want TotalCount=1", ssAfter, err)
	}
}

func TestCompactDiskAndKeyIndex_OneMillionEntriesBoundedRAM(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 1M-entry index memory test in -short mode")
	}

	const total = 1_000_000
	const indexBudget = 103 << 20 // B/2 at 1200Mi container limit (B = 206.4 MiB)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	idx := newCompactDiskIndex(indexBudget)
	defer idx.close()

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC).UnixNano()
	m := &models.Mock{Kind: models.MySQL}
	var rkBuf [1]string
	var wkBuf [2]string
	for i := 0; i < total; i++ {
		m.Name = fmt.Sprintf("m-%07d", i)
		ts := base + int64(total-1-i)*1000
		de := diskEntry{
			reqTsNano:   ts,
			resTsNano:   ts + 500,
			placeTsNano: ts,
			off:         int64(i) * 512,
			length:      512,
			respOff:     -1,
		}
		// Mix: 10% share ONE giant skewed cohort (100k entries on "giant:hot"),
		// 90% distributed across 50k keys; every entry also carries a requestKey.
		rkBuf[0] = fmt.Sprintf("MySQL\x00q-%05d", i%50000)
		wkBuf[0] = fmt.Sprintf("fine:%06d", i%250000)
		if i%10 == 0 {
			wkBuf[1] = "coarse:giant-hot"
		} else {
			wkBuf[1] = fmt.Sprintf("coarse:%05d", i%20000)
		}
		if err := idx.add(m, de, compactAddMeta{
			protocolPhase: i%100 == 0,
			hasClock:      true,
			clockID:       uint16(i % 3),
			listedKind:    true,
			pinned:        i < 100,
			requestKeys:   rkBuf[:],
			windowKeys:    wkBuf[:],
		}); err != nil {
			t.Fatalf("idx.add(%d): %v", i, err)
		}
	}
	if err := idx.finalize(); err != nil {
		t.Fatalf("idx.finalize: %v", err)
	}

	if !idx.segmented {
		t.Fatalf("expected 1M entries to spill to segmented index (ram=%s)", FormatMiB(idx.ramBytes()))
	}
	if !idx.keyIndex.segmented {
		t.Fatalf("expected 3M key postings to spill to 1,024-bucket disk key index")
	}

	// Verify exact lookup on giant 100k cohort + fine key + name lookup.
	giantSum, err := idx.keyIndex.summary("coarse:giant-hot", true)
	if err != nil {
		t.Fatalf("giant summary: %v", err)
	}
	if giantSum.TotalCount != total/10 {
		t.Fatalf("giant cohort count = %d, want %d", giantSum.TotalCount, total/10)
	}
	var streamed int
	if err := idx.keyIndex.streamGlobalIdxs("coarse:giant-hot", true, 4096, func(chunk []uint32) bool {
		for j := 1; j < len(chunk); j++ {
			if chunk[j] <= chunk[j-1] {
				t.Fatalf("streamGlobalIdxs out of canonical order: %d <= %d", chunk[j], chunk[j-1])
			}
		}
		streamed += len(chunk)
		return true
	}); err != nil {
		t.Fatalf("streamGlobalIdxs: %v", err)
	}
	if streamed != total/10 {
		t.Fatalf("streamed = %d, want %d", streamed, total/10)
	}

	if _, ok, err := idx.findByName("m-0500000"); err != nil || !ok {
		t.Fatalf("findByName(m-0500000) = (%v, %v), want found", ok, err)
	}

	// ShrinkCaches drops LRU caches; verify steady-state RAM stays tiny!
	idx.shrinkCache()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	ram := idx.ramBytes()
	var heapDelta int64
	if after.HeapAlloc > before.HeapAlloc {
		heapDelta = int64(after.HeapAlloc - before.HeapAlloc)
	}
	t.Logf("1M-entry index + 3M key postings: reportedRAM=%s heapDelta=%s segments=%d keySegmented=%v",
		FormatMiB(ram), FormatMiB(heapDelta), len(idx.segments), idx.keyIndex.segmented)

	if ram > 4<<20 {
		t.Fatalf("post-shrink reported index RAM = %s, want <= 4.0 MiB", FormatMiB(ram))
	}
	if heapDelta > 40<<20 {
		t.Fatalf("1M-entry post-GC HeapAlloc delta = %s, want <= 40.0 MiB (must stay far below 103 MiB index budget)", FormatMiB(heapDelta))
	}
}
