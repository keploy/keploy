package proxy

import (
	"fmt"
	"math"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// keptStore is a store of six per-test recordings named prefix0..prefix5,
// all on disk.
func keptStore(t *testing.T, prefix string) *DiskMocks {
	t.Helper()
	d, err := newDiskMocks(zap.NewNop(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	for i := range 6 {
		m := perTestMockAt(fmt.Sprintf("%s%d", prefix, i), int64(100+i))
		m.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/%s/%d", prefix, i)}
		if err := d.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	d.Finalize()
	return d
}

// recordedVisits are the recordings RangeRecordedBefore visits of d, all of
// them.
func recordedVisits(t *testing.T, d *DiskMocks) []*models.Mock {
	t.Helper()
	var out []*models.Mock
	if err := d.RangeRecordedBefore(time.Unix(1000, 0), func(m *models.Mock) bool {
		out = append(out, m)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// The learn step's reads of the set's recordings on disk
// (RangeRecordedBefore), kept by the learn tracker's set
// (learn.Tracker.KeepRecording), visit the same recordings in the same
// order, each equal to the one decoded at each read, whether the set
// decodes them now (cold), keeps them (warm) or has no room for them (a
// keeper that keeps none): what the learn step decides of them is the
// same. Warm, they are decoded once for the set, not once per call; with
// no room, or with no keeper, at each read. Each visit is handed a
// recording of its own.
func TestDiskRecordedBeforeKeptVisitsTheSameRecordingsDecodedOnce(t *testing.T) {
	d := keptStore(t, "m")
	plain := recordedVisits(t, d)
	if len(plain) != 6 || d.RecordedReads() != 6 {
		t.Fatalf("with no keeper: %d visits, %d decodes; want 6, 6", len(plain), d.RecordedReads())
	}
	tr := learn.NewTracker()
	tr.NewSet()
	d.SetRecordingKeeper(tr.KeepRecording)
	for _, c := range []struct {
		name  string
		reads int64
	}{{"cold", 12}, {"warm", 12}, {"warm again", 12}} {
		got := recordedVisits(t, d)
		if !reflect.DeepEqual(got, plain) {
			t.Fatalf("%s: visited %v; want the recordings as decoded at each read %v", c.name, got, plain)
		}
		if d.RecordedReads() != c.reads {
			t.Errorf("%s: %d decodes in all; want %d", c.name, d.RecordedReads(), c.reads)
		}
		got[0].Name, got[0].Spec.HTTPReq = "edited", nil
	}
	d.SetRecordingKeeper(nil)
	if got := recordedVisits(t, d); !reflect.DeepEqual(got, plain) || d.RecordedReads() != 18 {
		t.Errorf("no keeper: visited %v with %d decodes in all; want %v with 18", got, d.RecordedReads(), plain)
	}
	d.SetRecordingKeeper(func(_ string, _ int64, decode func() (*models.Mock, error)) (*models.Mock, error) { return decode() })
	if got := recordedVisits(t, d); !reflect.DeepEqual(got, plain) || d.RecordedReads() != 24 {
		t.Errorf("no room: visited %v with %d decodes in all; want %v with 24", got, d.RecordedReads(), plain)
	}
}

// A store that reads its records otherwise from now on (SetOnLoad: what a
// set's first cycle learned, for its retry cycles) visits them as it reads
// them now, not as its keeper kept them; two stores' records, at the same
// offsets, are each their own store's; and the size a store hands its
// keeper is more than the recording's record, which the decoded recording
// holds and more.
func TestDiskRecordedBeforeKeptReadsAsTheStoreReadsNow(t *testing.T) {
	d := keptStore(t, "m")
	tr := learn.NewTracker()
	tr.NewSet()
	var sizes []int64
	d.SetRecordingKeeper(func(key string, size int64, decode func() (*models.Mock, error)) (*models.Mock, error) {
		sizes = append(sizes, size)
		return tr.KeepRecording(key, size, decode)
	})
	first := recordedVisits(t, d)
	if len(sizes) != len(first) {
		t.Fatalf("the keeper was handed %d of the %d records visited; want each once", len(sizes), len(first))
	}
	for i, m := range first {
		if sizes[i] <= m.StoredSize() {
			t.Errorf("%s: handed its keeper as %d bytes; want more than its record's %d", m.Name, sizes[i], m.StoredSize())
		}
	}
	d.SetOnLoad(func(m *models.Mock) { m.Spec.Metadata = map[string]string{"learned": "yes"} })
	for _, m := range recordedVisits(t, d) {
		if m.Spec.Metadata["learned"] != "yes" {
			t.Errorf("%s: visited as kept before the store read it otherwise; want it as read now", m.Name)
		}
	}
	if d.RecordedReads() != 12 {
		t.Errorf("%d decodes in all; want 12, each record read again once the store reads it otherwise", d.RecordedReads())
	}
	other := keptStore(t, "n")
	other.SetRecordingKeeper(tr.KeepRecording)
	for i, m := range recordedVisits(t, other) {
		if want := fmt.Sprintf("n%d", i); m.Name != want {
			t.Errorf("another store's record %d visited as %s; want %s", i, m.Name, want)
		}
	}
	if other.RecordedReads() != 6 {
		t.Errorf("another store decoded %d of its six records; want 6", other.RecordedReads())
	}
}

// Whole-kind (RangeKind) and whole-set sentinel (RangeRecordedBefore with
// year >= 2200) walks keep decoded recordings in learn.Tracker.KeepRecording
// all-or-nothing when the entire walk fits within maxWholeWalkKeeperBytes
// (8 MiB estimated decoded), and keep NOTHING in keeper when the walk exceeds
// that limit. Real learn-step reads (RangeRecordedBefore with a recording
// timestamp) and narrow keyed reads (RangeKeys) remain kept as before.
func TestDiskMocks_WholeKindAndWholeSetWalksLeaveKeeperTierEmpty(t *testing.T) {
	everCut := time.Unix(0, math.MaxInt64)

	for _, indexBudget := range []int64{0, 16 << 20} {
		mode := "non_compact"
		if indexBudget > 0 {
			mode = "compact"
		}
		t.Run(mode, func(t *testing.T) {
			// A. Large kind (> 8 MiB estimated decoded): RangeKind (uncached and
			// cached), RangeRecordedBefore(everCut), RangeAll, RangeAllRequestsOnly,
			// and StreamRecorded must all leave the keeper tier completely empty,
			// while RangeKeys and real learn-step RangeRecordedBefore keep working.
			dLarge, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget(large): %v", err)
			}
			t.Cleanup(func() { _ = dLarge.Close() })
			if indexBudget > 0 {
				dLarge.SetIndexBudget(indexBudget)
			}
			base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
			// 160 records with ~32 KiB bodies => ~64 KiB estimated decoded each
			// (~10 MiB total > 8 MiB cap), fast to build and decode in unit tests.
			const nLarge = 160
			var wantLarge []string
			for i := 0; i < nLarge; i++ {
				m := makeCommonStoreMock(fmt.Sprintf("big-%03d", i), models.HTTP, base.Add(time.Duration(i)*time.Second), fmt.Sprintf("/k/%d", i%16), 32<<10)
				wantLarge = append(wantLarge, m.Name)
				if err := dLarge.Add(m); err != nil {
					t.Fatalf("Add large %d: %v", i, err)
				}
			}
			dLarge.Finalize()

			trLarge := learn.NewTracker()
			trLarge.NewSet()
			var largeKeeperCalls int
			dLarge.SetRecordingKeeper(func(key string, size int64, decode func() (*models.Mock, error)) (*models.Mock, error) {
				largeKeeperCalls++
				return trLarge.KeepRecording(key, size, decode)
			})

			// 1. Two full RangeKind walks (uncached + kindCache) over >8 MiB kind
			// visit the exact same recordings in order and leave keeper empty.
			for pass := 0; pass < 2; pass++ {
				var got []string
				if err := dLarge.RangeKind(models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
					m, lerr := load()
					if lerr != nil || m == nil || m.Name != name {
						t.Fatalf("RangeKind pass %d load(%s) = (%v, %v)", pass, name, m, lerr)
					}
					got = append(got, m.Name)
					return true
				}); err != nil {
					t.Fatalf("RangeKind pass %d: %v", pass, err)
				}
				if !reflect.DeepEqual(got, wantLarge) {
					t.Fatalf("RangeKind pass %d order mismatch (len %d vs %d)", pass, len(got), len(wantLarge))
				}
			}
			// 2. Whole-set sentinel RangeRecordedBefore(everCut) over >8 MiB set
			// visits every recording in order and leaves keeper empty.
			var gotEver []string
			if err := dLarge.RangeRecordedBefore(everCut, func(m *models.Mock) bool {
				gotEver = append(gotEver, m.Name)
				return true
			}); err != nil {
				t.Fatalf("RangeRecordedBefore(everCut): %v", err)
			}
			if !reflect.DeepEqual(gotEver, wantLarge) {
				t.Fatalf("RangeRecordedBefore(everCut) order mismatch (len %d vs %d)", len(gotEver), len(wantLarge))
			}
			// 3. RangeAll, RangeAllRequestsOnly, StreamRecorded leave keeper empty.
			allCount := 0
			if err := dLarge.RangeAll(func(_ string, load func() (*models.Mock, error)) bool {
				if m, lerr := load(); lerr != nil || m == nil {
					t.Fatalf("RangeAll load: %v", lerr)
				}
				allCount++
				return true
			}); err != nil || allCount != nLarge {
				t.Fatalf("RangeAll = (%d, %v), want (%d, nil)", allCount, err, nLarge)
			}
			reqOnlyCount := 0
			if err := dLarge.RangeAllRequestsOnly(func(_ string, load func() (*models.Mock, error)) bool {
				if m, lerr := load(); lerr != nil || m == nil {
					t.Fatalf("RangeAllRequestsOnly load: %v", lerr)
				}
				reqOnlyCount++
				return true
			}); err != nil || reqOnlyCount != nLarge {
				t.Fatalf("RangeAllRequestsOnly = (%d, %v), want (%d, nil)", reqOnlyCount, err, nLarge)
			}
			streamCount := 0
			if err := dLarge.StreamRecorded(func(m *models.Mock) bool {
				if m == nil {
					t.Fatal("StreamRecorded nil mock")
				}
				streamCount++
				return true
			}); err != nil || streamCount != nLarge {
				t.Fatalf("StreamRecorded = (%d, %v), want (%d, nil)", streamCount, err, nLarge)
			}
			if largeKeeperCalls != 0 || trLarge.RecordingDecodes() != 0 {
				t.Fatalf("large whole-kind/whole-set walks populated keeper: keeperCalls=%d tr.RecordingDecodes=%d, want 0, 0", largeKeeperCalls, trLarge.RecordingDecodes())
			}

			// 4. Narrow keyed read (RangeKeys) still uses keeper and decodes once.
			probeKeys := models.RequestKeys(makeCommonStoreMock("probe", models.HTTP, base, "/k/0", 0))
			readsBeforeKeys := dLarge.RecordedReads()
			keyMatches := 0
			for iter := 0; iter < 3; iter++ {
				cur := 0
				if err := dLarge.RangeKeys(models.HTTP, probeKeys, func(_ string, load func() (*models.Mock, error)) bool {
					m, lerr := load()
					if lerr != nil || m == nil {
						t.Fatalf("RangeKeys iter %d: %v", iter, lerr)
					}
					cur++
					return true
				}); err != nil {
					t.Fatalf("RangeKeys iter %d: %v", iter, err)
				}
				keyMatches = cur
			}
			if keyMatches == 0 {
				t.Fatal("RangeKeys matched 0 recordings")
			}
			if got := dLarge.RecordedReads() - readsBeforeKeys; got != int64(keyMatches) {
				t.Fatalf("RangeKeys 3x decoded %d records, want %d (keeper active)", got, keyMatches)
			}

			// 5. Real learn-step RangeRecordedBefore (recording timestamp, year 2026)
			// still uses keeper unchanged regardless of store size.
			learnCut := base.Add(9 * time.Second) // first 10 records
			readsBeforeLearn := dLarge.RecordedReads()
			for iter := 0; iter < 3; iter++ {
				got := 0
				if err := dLarge.RangeRecordedBefore(learnCut, func(m *models.Mock) bool {
					if m != nil {
						got++
					}
					return true
				}); err != nil {
					t.Fatalf("RangeRecordedBefore(learnCut) iter %d: %v", iter, err)
				}
				if got != 10 {
					t.Fatalf("RangeRecordedBefore(learnCut) iter %d got %d, want 10", iter, got)
				}
			}
			if got := dLarge.RecordedReads() - readsBeforeLearn; got > 10 {
				t.Fatalf("learn-step RangeRecordedBefore 3x decoded %d records, want <= 10 (keeper active)", got)
			}

			// B. Small kind (<= 8 MiB estimated decoded): RangeKind and
			// RangeRecordedBefore(everCut) stay warm in keeper (single decode across
			// repeated walks) so small sets stay as fast as before.
			dSmall, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget(small): %v", err)
			}
			t.Cleanup(func() { _ = dSmall.Close() })
			if indexBudget > 0 {
				dSmall.SetIndexBudget(indexBudget)
			}
			const nSmall = 12
			for i := 0; i < nSmall; i++ {
				m := makeCommonStoreMock(fmt.Sprintf("sm-%02d", i), models.Mongo, base.Add(time.Duration(i)*time.Second), "orders", 128)
				if err := dSmall.Add(m); err != nil {
					t.Fatalf("Add small %d: %v", i, err)
				}
			}
			dSmall.Finalize()
			trSmall := learn.NewTracker()
			trSmall.NewSet()
			dSmall.SetRecordingKeeper(trSmall.KeepRecording)
			for iter := 0; iter < 5; iter++ {
				got := 0
				if err := dSmall.RangeKind(models.Mongo, func(_ string, load func() (*models.Mock, error)) bool {
					if m, lerr := load(); lerr != nil || m == nil {
						t.Fatalf("small RangeKind iter %d: %v", iter, lerr)
					}
					got++
					return true
				}); err != nil || got != nSmall {
					t.Fatalf("small RangeKind iter %d = (%d, %v), want (%d, nil)", iter, got, err, nSmall)
				}
			}
			if got := dSmall.RecordedReads(); got != nSmall {
				t.Fatalf("small RangeKind 5x decoded %d records, want %d (kept warm)", got, nSmall)
			}
			// Small whole-set sentinel RangeRecordedBefore(everCut) also hits keeper.
			for iter := 0; iter < 3; iter++ {
				got := 0
				if err := dSmall.RangeRecordedBefore(everCut, func(m *models.Mock) bool {
					if m != nil {
						got++
					}
					return true
				}); err != nil || got != nSmall {
					t.Fatalf("small RangeRecordedBefore(everCut) iter %d = (%d, %v), want (%d, nil)", iter, got, err, nSmall)
				}
			}
			if got := dSmall.RecordedReads(); got != nSmall {
				t.Fatalf("small RangeRecordedBefore(everCut) decoded %d total, want %d (warm hit)", got, nSmall)
			}
		})
	}
}

// TestDiskMocks_SpilledMySQLAnswersRespectKeeperCap verifies that spilled
// MySQL answers (hydrated by readAt) count toward the 8 MiB whole-kind and
// whole-set keeper cap while HTTP lazy-spilled answers stay warm in RangeKind.
func TestDiskMocks_SpilledMySQLAnswersRespectKeeperCap(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	everCut := time.Unix(0, math.MaxInt64)
	year9999 := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	bigCell := strings.Repeat("r", 16<<10)

	for _, indexBudget := range []int64{0, 16 << 20} {
		mode := "non_compact"
		if indexBudget > 0 {
			mode = "compact"
		}
		t.Run(mode, func(t *testing.T) {
			d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = d.Close() })
			if indexBudget > 0 {
				d.SetIndexBudget(indexBudget)
			}
			// 200 MySQL mocks with ~16 KiB spilled answers: e.length alone is
			// ~1 KiB/mock (~0.6 MiB << 8 MiB), while 200 * 4.5 * 16 KiB > 14 MiB.
			const nMySQL = 200
			for i := 0; i < nMySQL; i++ {
				ts := base.Add(time.Duration(i) * time.Millisecond)
				m := &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.MySQL,
					Name:    fmt.Sprintf("mysql-spilled-%03d", i),
					Spec: models.MockSpec{
						Metadata: map[string]string{"name": "MySQL", "type": "mocks"},
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 24, SequenceID: 0}, Type: "COM_QUERY"},
								Message: &mysql.QueryPacket{Query: fmt.Sprintf("SELECT * FROM big_rows WHERE id = %d", i)},
							},
						}},
						MySQLResponses: []mysql.Response{{
							PacketBundle: mysql.PacketBundle{
								Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(bigCell)), SequenceID: 1}, Type: "TextResultSet"},
								Message: &mysql.QueryPacket{Query: bigCell},
							},
						}},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				}
				if err := d.Add(m); err != nil {
					t.Fatalf("Add mysql %d: %v", i, err)
				}
			}
			d.Finalize()

			tr := learn.NewTracker()
			tr.NewSet()
			var keeperCalls int
			d.SetRecordingKeeper(func(key string, size int64, decode func() (*models.Mock, error)) (*models.Mock, error) {
				keeperCalls++
				return tr.KeepRecording(key, size, decode)
			})
			for pass := 0; pass < 2; pass++ {
				seen := 0
				if err := d.RangeKind(models.MySQL, func(_ string, load func() (*models.Mock, error)) bool {
					m, lerr := load()
					if lerr != nil || m == nil || len(m.Spec.MySQLResponses) == 0 {
						t.Fatalf("RangeKind mysql pass %d: m=%v err=%v", pass, m, lerr)
					}
					seen++
					return true
				}); err != nil || seen != nMySQL {
					t.Fatalf("RangeKind mysql pass %d: seen=%d err=%v", pass, seen, err)
				}
			}
			seenEver := 0
			if err := d.RangeRecordedBefore(everCut, func(m *models.Mock) bool {
				if m != nil {
					seenEver++
				}
				return true
			}); err != nil || seenEver != nMySQL {
				t.Fatalf("RangeRecordedBefore(everCut): seen=%d err=%v", seenEver, err)
			}
			// Year 9999 sentinel also recognized as whole-set cutoff.
			_ = d.RangeRecordedBefore(year9999, func(_ *models.Mock) bool { return true })
			if keeperCalls != 0 || tr.RecordingDecodes() != 0 {
				t.Fatalf("spilled MySQL whole-kind/whole-set walks populated keeper: keeperCalls=%d tr.RecordingDecodes=%d, want 0, 0",
					keeperCalls, tr.RecordingDecodes())
			}

			// HTTP spilled answers stay on disk (lazy hydration), so a small
			// HTTP kind with spilled responses still stays warm in keeper.
			dHTTP, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget(http): %v", err)
			}
			t.Cleanup(func() { _ = dHTTP.Close() })
			if indexBudget > 0 {
				dHTTP.SetIndexBudget(indexBudget)
			}
			const nHTTP = 100
			bigHTTPResp := strings.Repeat("h", 20<<10)
			for i := 0; i < nHTTP; i++ {
				ts := base.Add(time.Duration(i) * time.Millisecond)
				m := &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.HTTP,
					Name:    fmt.Sprintf("http-spilled-%03d", i),
					Spec: models.MockSpec{
						Metadata:         map[string]string{"name": "Http", "type": "mocks"},
						HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/h/%d", i)},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: bigHTTPResp},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				}
				if err := dHTTP.Add(m); err != nil {
					t.Fatalf("Add http %d: %v", i, err)
				}
			}
			dHTTP.Finalize()
			trH := learn.NewTracker()
			trH.NewSet()
			dHTTP.SetRecordingKeeper(trH.KeepRecording)
			for pass := 0; pass < 3; pass++ {
				seen := 0
				if err := dHTTP.RangeKind(models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
					if m, lerr := load(); lerr != nil || m == nil {
						t.Fatalf("RangeKind http pass %d: %v", pass, lerr)
					}
					seen++
					return true
				}); err != nil || seen != nHTTP {
					t.Fatalf("RangeKind http pass %d: seen=%d err=%v", pass, seen, err)
				}
			}
			if got := dHTTP.RecordedReads(); got != nHTTP {
				t.Fatalf("small HTTP kind with lazy-spilled answers decoded %d times across 3 passes, want %d", got, nHTTP)
			}
		})
	}
}

// TestDiskMocks_WholeKindKeeperBudgetRows measures the exact small-set speed
// rows (1,000 repeated RangeKind walks at 200 and 1,000 recordings across
// MongoDB, MySQL, and HTTP/1.1) and 30,000-recording live heap after GC when
// KEPLOY_KEEPER_BENCH=1 is set.
func TestDiskMocks_WholeKindKeeperBudgetRows(t *testing.T) {
	if os.Getenv("KEPLOY_KEEPER_BENCH") != "1" {
		t.Skip("set KEPLOY_KEEPER_BENCH=1 to run 200/1000 speed and 30k heap rows")
	}
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	everCut := time.Unix(0, math.MaxInt64)
	kinds := []models.Kind{models.Mongo, models.MySQL, models.HTTP}

	makeKindMock := func(name string, kind models.Kind, ts time.Time, idx int) *models.Mock {
		if kind == models.MySQL {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"name": "MySQL", "type": "mocks"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 24, SequenceID: 0}, Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Query: fmt.Sprintf("SELECT id, name FROM orders WHERE id = %d", idx)},
						},
					}},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}
		return makeCommonStoreMock(name, kind, ts, fmt.Sprintf("/item/%d", idx), 128)
	}

	for _, n := range []int{200, 1000} {
		for _, kind := range kinds {
			t.Run(fmt.Sprintf("small_%s_%d", kind, n), func(t *testing.T) {
				d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = d.Close() })
				d.SetIndexBudget(16 << 20)
				for i := 0; i < n; i++ {
					if err := d.Add(makeKindMock(fmt.Sprintf("%s-%05d", kind, i), kind, base.Add(time.Duration(i)*time.Millisecond), i)); err != nil {
						t.Fatal(err)
					}
				}
				d.Finalize()
				tr := learn.NewTracker()
				tr.NewSet()
				d.SetRecordingKeeper(tr.KeepRecording)

				start := time.Now()
				for call := 0; call < 1000; call++ {
					seen := 0
					if err := d.RangeKind(kind, func(_ string, load func() (*models.Mock, error)) bool {
						m, lerr := load()
						if lerr != nil || m == nil {
							t.Fatalf("load err: %v", lerr)
						}
						seen++
						return true
					}); err != nil || seen != n {
						t.Fatalf("call %d: seen=%d err=%v", call, seen, err)
					}
				}
				dur := time.Since(start)
				t.Logf("ROW=small_%s_%d calls=1000 wall_ms=%.2f reads=%d keeper_decodes=%d",
					kind, n, float64(dur.Microseconds())/1000.0, d.RecordedReads(), tr.RecordingDecodes())
			})
		}
	}

	for _, kind := range kinds {
		t.Run(fmt.Sprintf("heap30k_%s", kind), func(t *testing.T) {
			d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Close() })
			d.SetIndexBudget(16 << 20)
			const n = 30000
			for i := 0; i < n; i++ {
				if err := d.Add(makeKindMock(fmt.Sprintf("%s-%05d", kind, i), kind, base.Add(time.Duration(i)*time.Millisecond), i)); err != nil {
					t.Fatal(err)
				}
			}
			d.Finalize()
			tr := learn.NewTracker()
			tr.NewSet()
			d.SetRecordingKeeper(tr.KeepRecording)

			runtime.GC()
			var before runtime.MemStats
			runtime.ReadMemStats(&before)

			seen := 0
			if err := d.RangeKind(kind, func(_ string, load func() (*models.Mock, error)) bool {
				if m, lerr := load(); lerr != nil || m == nil {
					t.Fatalf("RangeKind load: %v", lerr)
				}
				seen++
				return true
			}); err != nil || seen != n {
				t.Fatalf("RangeKind 30k: seen=%d err=%v", seen, err)
			}
			everSeen := 0
			if err := d.RangeRecordedBefore(everCut, func(m *models.Mock) bool {
				if m != nil {
					everSeen++
				}
				return true
			}); err != nil || everSeen != n {
				t.Fatalf("RangeRecordedBefore(everCut) 30k: seen=%d err=%v", everSeen, err)
			}

			runtime.GC()
			var after runtime.MemStats
			runtime.ReadMemStats(&after)
			deltaMB := float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / (1024 * 1024)
			t.Logf("ROW=heap30k_%s before_mb=%.2f after_mb=%.2f delta_mb=%.2f keeper_decodes=%d",
				kind, float64(before.HeapAlloc)/(1024*1024), float64(after.HeapAlloc)/(1024*1024), deltaMB, tr.RecordingDecodes())
		})
	}
}
