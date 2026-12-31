package proxy

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func forceGCHeapAlloc() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

func makeBenchHTTPMock(i int, base time.Time) *models.Mock {
	ts := base.Add(time.Duration(i) * time.Millisecond)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    fmt.Sprintf("http-mock-%05d", i),
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name":   "Http",
				"type":   "HTTP_CLIENT",
				"connID": fmt.Sprint(i % 16),
			},
			HTTPReq: &models.HTTPReq{
				Method:     "GET",
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        fmt.Sprintf("http://api.internal/items?id=%d", i),
				Header: map[string]string{
					"Host":       "api.internal",
					"Accept":     "application/json",
					"User-Agent": "keploy-bench/1.0",
				},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type": "application/json",
				},
				Body: fmt.Sprintf(`{"id":%d,"status":"ok","name":"item-%05d"}`, i, i),
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

func makeBenchMySQLMock(i int, base time.Time) *models.Mock {
	ts := base.Add(time.Duration(i) * time.Millisecond)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    fmt.Sprintf("mysql-mock-%05d", i),
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":   "config",
				"connID": fmt.Sprint(i % 16),
			},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 48, SequenceID: 0},
						Type:   "COM_QUERY",
					},
					Message: &mysql.QueryPacket{
						Command: 3,
						Query:   fmt.Sprintf("SELECT id, name, status FROM items WHERE id = %d", i),
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 64, SequenceID: 1},
						Type:   "TextResultSet",
					},
					Message: &mysql.TextResultSet{
						Columns: []*mysql.ColumnDefinition41{
							{Catalog: "def", Schema: "app", Table: "items", OrgTable: "items", Name: "id", OrgName: "id"},
							{Catalog: "def", Schema: "app", Table: "items", OrgTable: "items", Name: "name", OrgName: "name"},
						},
						Rows: []*mysql.TextRow{{
							Values: []mysql.ColumnEntry{
								{Name: "id", Value: fmt.Sprint(i)},
								{Name: "name", Value: fmt.Sprintf("item-%05d", i)},
							},
						}},
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

// TestDiskMocksFinalizeReleasesEncodeBuffers verifies that once loading is
// done (Finalize), DiskMocks no longer pins its gob encode buffers, file write
// buffer, idle decoder read slices, or tens of MiB of encoded gob byte slices
// in Go heap after GC.
func TestDiskMocksFinalizeReleasesEncodeBuffers(t *testing.T) {
	base := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

	t.Run("http_30k_held_heap", func(t *testing.T) {
		const n = 30000
		// Warm up one-time package caches (gob type info, RequestKeys) before
		// taking the heap baseline so the delta measures DiskMocks retention alone.
		{
			warm, err := NewDiskMocks(zap.NewNop())
			if err != nil {
				t.Fatalf("warmup NewDiskMocks: %v", err)
			}
			warm.SetIndexBudget(32 << 20)
			for i := 0; i < 64; i++ {
				if err := warm.Add(makeBenchHTTPMock(i, base)); err != nil {
					t.Fatalf("warmup Add(%d): %v", i, err)
				}
			}
			warm.Finalize()
			_ = warm.Close()
		}

		measure := func(budget int64) (delta uint64, res, disk int64) {
			before := forceGCHeapAlloc()
			var (
				d   *DiskMocks
				err error
			)
			if budget < 0 {
				d, err = NewDiskMocks(zap.NewNop())
			} else {
				d, err = NewDiskMocksWithBudget(zap.NewNop(), budget)
			}
			if err != nil {
				t.Fatalf("NewDiskMocks(%d): %v", budget, err)
			}
			defer func() { _ = d.Close() }()
			d.SetIndexBudget(32 << 20)

			for i := 0; i < n; i++ {
				if err := d.Add(makeBenchHTTPMock(i, base)); err != nil {
					t.Fatalf("Add(%d): %v", i, err)
				}
			}
			d.Finalize()

			after := forceGCHeapAlloc()
			if after > before {
				delta = after - before
			}
			res, disk = d.ResidentBytes(), d.DiskBytes()

			// Verify records from both resident and disk tiers remain bit-exact after Finalize.
			for _, idx := range []int{0, 10, n / 2, n - 1} {
				want := makeBenchHTTPMock(idx, base)
				got := servedRead(t, d, want.Name)
				if got.Spec.HTTPResp == nil || got.Spec.HTTPResp.Body != want.Spec.HTTPResp.Body {
					t.Fatalf("mock %s body mismatch: got=%v want=%q", want.Name, got.Spec.HTTPResp, want.Spec.HTTPResp.Body)
				}
			}
			if d.DecodersBuilt() != 1 {
				t.Fatalf("http_30k(budget=%d) built %d decoders, want 1", budget, d.DecodersBuilt())
			}
			runtime.KeepAlive(d)
			return delta, res, disk
		}

		zeroDelta, _, _ := measure(0)
		defDelta, defRes, defDisk := measure(-1)
		t.Logf("http_30k: defaultDelta=%.2f MiB zeroBudgetDelta=%.2f MiB residentBytes=%.2f MiB diskBytes=%.2f MiB",
			float64(defDelta)/(1<<20), float64(zeroDelta)/(1<<20), float64(defRes)/(1<<20), float64(defDisk)/(1<<20))

		if defRes > residentBudgetBytes {
			t.Fatalf("http_30k ResidentBytes = %d, want <= %d", defRes, residentBudgetBytes)
		}
		if defDisk < 8<<20 {
			t.Fatalf("http_30k DiskBytes = %d, want >= 8 MiB spilled to temp file", defDisk)
		}
		const maxHeldMiB = 8
		if defDelta > maxHeldMiB<<20 {
			t.Fatalf("http_30k held heap after Finalize+GC = %.2f MiB (residentBytes=%.2f MiB), want <= %d MiB",
				float64(defDelta)/(1<<20), float64(defRes)/(1<<20), maxHeldMiB)
		}
		if defDelta > zeroDelta+(2<<20) {
			t.Fatalf("http_30k default store held %.2f MiB more heap than budget=0 (default=%.2f MiB, zero=%.2f MiB, residentBytes=%.2f MiB), want <= 2 MiB overhead",
				float64(defDelta-zeroDelta)/(1<<20), float64(defDelta)/(1<<20), float64(zeroDelta)/(1<<20), float64(defRes)/(1<<20))
		}
	})

	t.Run("mysql_30k_held_heap", func(t *testing.T) {
		const n = 30000
		before := forceGCHeapAlloc()

		d, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		defer func() { _ = d.Close() }()
		d.SetIndexBudget(32 << 20)

		for i := 0; i < n; i++ {
			if err := d.Add(makeBenchMySQLMock(i, base)); err != nil {
				t.Fatalf("Add(%d): %v", i, err)
			}
		}
		d.Finalize()

		after := forceGCHeapAlloc()
		var delta uint64
		if after > before {
			delta = after - before
		}
		t.Logf("mysql_30k: delta=%.2f MiB residentBytes=%.2f MiB diskBytes=%.2f MiB",
			float64(delta)/(1<<20), float64(d.ResidentBytes())/(1<<20), float64(d.DiskBytes())/(1<<20))

		for _, idx := range []int{0, 10, n / 2, n - 1} {
			want := makeBenchMySQLMock(idx, base)
			got := servedRead(t, d, want.Name)
			if len(got.Spec.MySQLRequests) != 1 || len(got.Spec.MySQLResponses) != 1 {
				t.Fatalf("mock %s mysql payload missing", want.Name)
			}
		}
		if d.DecodersBuilt() != 1 {
			t.Fatalf("mysql_30k built %d decoders, want 1", d.DecodersBuilt())
		}
		runtime.KeepAlive(d)

		if d.ResidentBytes() > residentBudgetBytes {
			t.Fatalf("mysql_30k ResidentBytes = %d, want <= %d", d.ResidentBytes(), residentBudgetBytes)
		}
		if d.DiskBytes() < 10<<20 {
			t.Fatalf("mysql_30k DiskBytes = %d, want >= 10 MiB spilled to temp file", d.DiskBytes())
		}
		const maxHeldMiB = 8
		if delta > maxHeldMiB<<20 {
			t.Fatalf("mysql_30k held heap after Finalize+GC = %.2f MiB (residentBytes=%.2f MiB), want <= %d MiB",
				float64(delta)/(1<<20), float64(d.ResidentBytes())/(1<<20), maxHeldMiB)
		}
	})

	t.Run("large_request_encoder_and_kept_decoder_released", func(t *testing.T) {
		const payloadBytes = 12 << 20
		before := forceGCHeapAlloc()

		d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = d.Close() }()

		big := makeBenchHTTPMock(0, base)
		big.Spec.HTTPReq.Body = strings.Repeat("x", payloadBytes)
		if err := d.Add(big); err != nil {
			t.Fatalf("Add(big): %v", err)
		}
		small := makeBenchHTTPMock(1, base)
		if err := d.Add(small); err != nil {
			t.Fatalf("Add(small): %v", err)
		}
		big = nil
		d.Finalize()

		// Also verify keptDecoder does not pin the last decoded record slice.
		if _, err := d.LoadByNames([]string{small.Name}); err != nil {
			t.Fatalf("LoadByNames(small): %v", err)
		}

		after := forceGCHeapAlloc()
		var delta uint64
		if after > before {
			delta = after - before
		}
		d.mu.Lock()
		encNil := d.records.enc == nil
		encBufCap := d.records.encBuf.Cap()
		seenNil := d.records.seenTypes == nil
		fileBufCap := cap(d.fileBuf)
		d.mu.Unlock()
		d.records.mu.Lock()
		var maxIdleReaderSize int64
		for _, k := range d.records.free {
			if sz := k.in.Size(); sz > maxIdleReaderSize {
				maxIdleReaderSize = sz
			}
		}
		d.records.mu.Unlock()

		t.Logf("large_req: delta=%.2f MiB encNil=%v encBufCap=%d seenNil=%v fileBufCap=%d maxIdleReaderSize=%d",
			float64(delta)/(1<<20), encNil, encBufCap, seenNil, fileBufCap, maxIdleReaderSize)
		runtime.KeepAlive(d)

		if !encNil || encBufCap != 0 || !seenNil || fileBufCap != 0 || maxIdleReaderSize != 0 || delta > 4<<20 {
			t.Fatalf("writer/decoder buffers still held after Finalize+GC: delta=%.2f MiB encNil=%v encBufCap=%d seenNil=%v fileBufCap=%d maxIdleReaderSize=%d",
				float64(delta)/(1<<20), encNil, encBufCap, seenNil, fileBufCap, maxIdleReaderSize)
		}
	})

	t.Run("late_add_after_finalize_roundtrips_bit_exact", func(t *testing.T) {
		for _, budget := range []int64{0, residentBudgetBytes} {
			d, err := NewDiskMocksWithBudget(zap.NewNop(), budget)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget(%d): %v", budget, err)
			}
			first := makeBenchHTTPMock(0, base)
			spilled := bigMockAt("spilled-before", base.Add(time.Second), 2*responseSpillMinBytes)
			nested := mysqlExecMock("nested-before", base.Add(2*time.Second).Unix(), map[string]interface{}{"k": "v1"})
			for _, m := range []*models.Mock{first, spilled, nested} {
				if err := d.Add(m); err != nil {
					t.Fatalf("budget %d: Add(%s): %v", budget, m.Name, err)
				}
			}
			d.Finalize()

			// Late adds after Finalize must encode cleanly as standalone gob streams
			// while pre-finalize records keep decoding via lessons + kept decoders.
			lateHTTP := makeBenchHTTPMock(99, base.Add(10*time.Second))
			lateSpilled := bigMockAt("spilled-after", base.Add(11*time.Second), 2*responseSpillMinBytes)
			lateNested := mysqlExecMock("nested-after", base.Add(12*time.Second).Unix(), map[string]interface{}{"k": "v2"})
			for _, m := range []*models.Mock{lateHTTP, lateSpilled, lateNested} {
				if err := d.Add(m); err != nil {
					t.Fatalf("budget %d: late Add(%s): %v", budget, m.Name, err)
				}
			}
			d.Finalize()

			for _, m := range []*models.Mock{first, spilled, nested, lateHTTP, lateSpilled, lateNested} {
				want := freshAsStored(t, d, m)
				got := servedRead(t, d, m.Name)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("budget %d: mock %s mismatch after late Add+Finalize", budget, m.Name)
				}
			}
			_ = d.Close()
		}
	})
}

// TestDiskMocksFullDiskFallbackToMemory proves that when the temp file cannot
// accept writes (full /tmp from the first write OR after partial flushes),
// DiskMocks fails open into memory up to its fallback cap and serves every
// recorded mock bit-for-bit identical to a fresh decode.
func TestDiskMocksFullDiskFallbackToMemory(t *testing.T) {
	base := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

	t.Run("full_from_first_write", func(t *testing.T) {
		d, err := NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = d.Close() }()

		// Replace d.f with a read-only file so every WriteAt fails immediately.
		roPath := t.TempDir() + "/ro.gob"
		if err := os.WriteFile(roPath, nil, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		roFile, err := os.Open(roPath)
		if err != nil {
			t.Fatalf("Open read-only: %v", err)
		}
		d.mu.Lock()
		_ = d.f.Close()
		d.f = roFile
		d.mu.Unlock()

		// Add ~1 MiB of mocks (> 64 KiB budget, > 256 KiB fileBuf, well under fallback cap).
		const n = 2000
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			m := makeBenchMySQLMock(i, base)
			mocks[i] = m
			if err := d.Add(m); err != nil {
				t.Fatalf("Add(%d) on full disk failed instead of falling back to memory: %v", i, err)
			}
		}
		if err := d.Flush(); err != nil {
			t.Fatalf("Flush on full disk failed: %v", err)
		}
		d.Finalize()

		if d.DiskBytes() != 0 {
			t.Fatalf("DiskBytes = %d, want 0 when disk was full from first write", d.DiskBytes())
		}
		if d.ResidentBytes() <= 512<<10 {
			t.Fatalf("ResidentBytes = %d, want > 512 KiB holding fallback tail", d.ResidentBytes())
		}
		for _, idx := range []int{0, 1, 200, n / 2, n - 2, n - 1} {
			want := freshAsStored(t, d, mocks[idx])
			got := servedRead(t, d, mocks[idx].Name)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("mock %s mismatch after full-disk fallback", mocks[idx].Name)
			}
		}
	})

	t.Run("full_after_partial_flushes", func(t *testing.T) {
		d, err := NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = d.Close() }()

		// Use a named writable temp file first so we can swap to a read-only fd
		// over the exact same bytes after partial flushes succeed.
		rwPath := t.TempDir() + "/partial.gob"
		rwFile, err := os.OpenFile(rwPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		d.mu.Lock()
		_ = d.f.Close()
		d.f = rwFile
		d.mu.Unlock()

		const firstHalf = 1500
		const total = 3000
		mocks := make([]*models.Mock, total)
		for i := 0; i < firstHalf; i++ {
			m := makeBenchMySQLMock(i, base)
			mocks[i] = m
			if err := d.Add(m); err != nil {
				t.Fatalf("Add(%d) before disk full: %v", i, err)
			}
		}
		if err := d.Flush(); err != nil {
			t.Fatalf("Flush before disk full: %v", err)
		}
		flushedBytes := d.DiskBytes()
		if flushedBytes == 0 {
			t.Fatal("precondition: expected partial flush to write > 0 bytes to disk")
		}

		// Simulate disk filling up mid-stream: swap to read-only handle over the same file.
		roFile, err := os.Open(rwPath)
		if err != nil {
			t.Fatalf("Open read-only: %v", err)
		}
		d.mu.Lock()
		_ = d.f.Close()
		d.f = roFile
		d.mu.Unlock()

		for i := firstHalf; i < total; i++ {
			m := makeBenchMySQLMock(i, base)
			mocks[i] = m
			if err := d.Add(m); err != nil {
				t.Fatalf("Add(%d) after mid-stream disk full failed: %v", i, err)
			}
		}
		if err := d.Flush(); err != nil {
			t.Fatalf("Flush after mid-stream disk full failed: %v", err)
		}
		d.Finalize()

		if d.DiskBytes() != flushedBytes {
			t.Fatalf("DiskBytes = %d, want preserved pre-full bytes %d", d.DiskBytes(), flushedBytes)
		}
		for _, idx := range []int{0, 10, firstHalf - 1, firstHalf, firstHalf + 10, total - 1} {
			want := freshAsStored(t, d, mocks[idx])
			got := servedRead(t, d, mocks[idx].Name)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("mock %s mismatch after mid-stream full-disk fallback", mocks[idx].Name)
			}
		}
	})
}
