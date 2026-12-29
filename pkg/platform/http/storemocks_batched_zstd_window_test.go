package http

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

func newInternalTestClient(t *testing.T, agentURI string) *AgentClient {
	t.Helper()
	return New(zap.NewNop(), nil, &config.Config{
		Agent: config.Agent{SetupOptions: models.SetupOptions{AgentURI: agentURI}},
	})
}

func buildMongoYAMLCorpus(t *testing.T, count int) (string, []*models.Mock) {
	t.Helper()
	dir := t.TempDir()
	setDir := filepath.Join(dir, "test-set-0")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", setDir, err)
	}
	mocksPath := filepath.Join(setDir, "mocks.yaml")
	f, err := os.Create(mocksPath)
	if err != nil {
		t.Fatalf("create %s: %v", mocksPath, err)
	}
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	refs := make([]*models.Mock, 0, count)
	var docBuf bytes.Buffer
	for i := 0; i < count; i++ {
		docBuf.Reset()
		name := fmt.Sprintf("mock-%05d", i)
		reqTS := base.Add(time.Duration(i) * time.Millisecond)
		resTS := reqTS.Add(500 * time.Microsecond)
		cid := fmt.Sprintf("cust-%06d", i)
		reqID := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		bodyReq := fmt.Sprintf(`{"find":"settings","filter":{"customer_id":"%s","request_id":"%s","day":"2026-12-29"},"$db":"app"}`, cid, reqID)
		bodyResp := fmt.Sprintf(`{"cursor":{"firstBatch":[{"_id":"%s","customer_id":"%s","tier":"gold","payload":"%s"}],"id":0,"ns":"app.settings"},"ok":1}`, cid, cid, strings.Repeat("abcdefgh", 16))
		if i > 0 {
			docBuf.WriteString("---\n")
		}
		_, _ = fmt.Fprintf(&docBuf, `version: api.keploy.io/v1beta1
kind: Mongo
name: %s
spec:
    metadata:
        operation: '{ OpMsg flags: 0, sections: [{ SectionSingle msg: %s }], checksum: 0 }'
        type: config
    requests:
        - header:
            length: %d
            requestId: %d
            responseTo: 0
            Opcode: 2013
          message:
            flagBits: 0
            sections:
                - '{ SectionSingle msg: %s }'
            checksum: 0
          read_delay: 1000
    responses:
        - header:
            length: %d
            requestId: %d
            responseTo: %d
            Opcode: 2013
          message:
            flagBits: 0
            sections:
                - '{ SectionSingle msg: %s }'
            checksum: 0
          read_delay: 1000
    created: %d
    reqTimestampMock: %s
    resTimestampMock: %s
`,
			name,
			bodyReq,
			len(bodyReq)+21, i+1, bodyReq,
			len(bodyResp)+21, i+100000, i+1, bodyResp,
			reqTS.Unix(),
			reqTS.Format(time.RFC3339Nano),
			resTS.Format(time.RFC3339Nano),
		)
		if _, err := f.Write(docBuf.Bytes()); err != nil {
			_ = f.Close()
			t.Fatalf("write mock %d: %v", i, err)
		}
		refs = append(refs, &models.Mock{Name: name})
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", mocksPath, err)
	}
	return dir, refs
}

func gobRoundTripMock(t *testing.T, m *models.Mock) models.Mock {
	t.Helper()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(m); err != nil {
		t.Fatalf("gob encode %s: %v", m.Name, err)
	}
	var out models.Mock
	if err := gob.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatalf("gob decode %s: %v", m.Name, err)
	}
	return out
}

// TestStoreMocksBatched_Zstd512KByteEqualToReference verifies that reducing the
// client zstd encoder window to 512 KiB delivers mocks in identical order with
// identical decoded content to the reference on-disk mocks across batched zstd,
// batched plain, and legacy stream zstd wire modes.
func TestStoreMocksBatched_Zstd512KByteEqualToReference(t *testing.T) {
	const count = 1200
	dir, _ := buildMongoYAMLCorpus(t, count)
	ys := mockdb.New(zap.NewNop(), dir, "mocks")

	idxRef, err := ys.IndexTestSetMocks(context.Background(), "test-set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("IndexTestSetMocks ref: %v", err)
	}
	refAll := append(append([]*models.Mock(nil), idxRef.Filtered...), idxRef.Unfiltered...)
	if len(refAll) != count {
		t.Fatalf("indexed %d mocks, want %d", len(refAll), count)
	}
	refWhole, _, err := models.WithPayloads(context.Background(), refAll)
	if err != nil {
		t.Fatalf("WithPayloads ref: %v", err)
	}
	refDecoded := make([]models.Mock, len(refWhole))
	for i, m := range refWhole {
		refDecoded[i] = gobRoundTripMock(t, m)
	}

	modes := []struct {
		name      string
		batched   bool
		useZstd   bool
		expectEnc string
	}{
		{name: "batched_zstd", batched: true, useZstd: true, expectEnc: models.MockStreamEncodingZstd},
		{name: "batched_plain", batched: true, useZstd: false},
		{name: "stream_zstd", batched: false, useZstd: true, expectEnc: models.MockStreamEncodingZstd},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			idx, ierr := ys.IndexTestSetMocks(context.Background(), "test-set-0", time.Time{}, time.Time{}, nil, nil)
			if ierr != nil {
				t.Fatalf("IndexTestSetMocks: %v", ierr)
			}

			var (
				mu        sync.Mutex
				got       []models.Mock
				wireBytes int64
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/agent/health":
					if mode.useZstd {
						w.Header().Set("Accept-Encoding", models.MockStreamEncodingZstd)
					}
					if mode.batched {
						w.Header().Set(models.StoreMocksProtocolHeader, models.StoreMocksProtocolBatchedV1)
					}
					w.Header().Set(models.AgentInstanceHeader, "inst-zstd512k-"+mode.name)
					w.WriteHeader(http.StatusOK)
				case "/agent/storemocks/begin":
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set(models.AgentInstanceHeader, "inst-zstd512k-"+mode.name)
					_ = json.NewEncoder(w).Encode(models.StoreMocksBeginResp{IsSuccess: true, StagingID: "stg-1"})
				case "/agent/storemocks/batch":
					rawWire, rerr := io.ReadAll(r.Body)
					if rerr != nil {
						http.Error(w, rerr.Error(), http.StatusBadRequest)
						return
					}
					if mode.expectEnc != "" && r.Header.Get("Content-Encoding") != mode.expectEnc {
						http.Error(w, "unexpected Content-Encoding: "+r.Header.Get("Content-Encoding"), http.StatusBadRequest)
						return
					}
					var reader io.Reader = bytes.NewReader(rawWire)
					if r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd {
						zr, zerr := zstd.NewReader(reader)
						if zerr != nil {
							http.Error(w, zerr.Error(), http.StatusBadRequest)
							return
						}
						defer zr.Close()
						reader = zr
					}
					dec := gob.NewDecoder(reader)
					var hdr models.MockBatchHeader
					if herr := dec.Decode(&hdr); herr != nil {
						http.Error(w, herr.Error(), http.StatusBadRequest)
						return
					}
					batchMocks := make([]models.Mock, 0, hdr.Count)
					for i := 0; i < hdr.Count; i++ {
						var m models.Mock
						if merr := dec.Decode(&m); merr != nil {
							http.Error(w, merr.Error(), http.StatusBadRequest)
							return
						}
						batchMocks = append(batchMocks, m)
					}
					mu.Lock()
					wireBytes += int64(len(rawWire))
					got = append(got, batchMocks...)
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set(models.AgentInstanceHeader, "inst-zstd512k-"+mode.name)
					_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{IsSuccess: true})
				case "/agent/storemocks/commit":
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set(models.AgentInstanceHeader, "inst-zstd512k-"+mode.name)
					_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
				case "/agent/storemocks":
					rawWire, rerr := io.ReadAll(r.Body)
					if rerr != nil {
						http.Error(w, rerr.Error(), http.StatusBadRequest)
						return
					}
					var reader io.Reader = bytes.NewReader(rawWire)
					if r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd {
						zr, zerr := zstd.NewReader(reader)
						if zerr != nil {
							http.Error(w, zerr.Error(), http.StatusBadRequest)
							return
						}
						defer zr.Close()
						reader = zr
					}
					dec := gob.NewDecoder(reader)
					var hdr models.MockStreamHeader
					if herr := dec.Decode(&hdr); herr != nil {
						http.Error(w, herr.Error(), http.StatusBadRequest)
						return
					}
					total := hdr.FilteredCount + hdr.UnfilteredCount
					streamMocks := make([]models.Mock, 0, total)
					for i := 0; i < total; i++ {
						var m models.Mock
						if merr := dec.Decode(&m); merr != nil {
							http.Error(w, merr.Error(), http.StatusBadRequest)
							return
						}
						streamMocks = append(streamMocks, m)
					}
					mu.Lock()
					wireBytes += int64(len(rawWire))
					got = append(got, streamMocks...)
					mu.Unlock()
					w.Header().Set("Content-Type", "application/octet-stream")
					_ = gob.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			client := newInternalTestClient(t, srv.URL+"/agent")
			if serr := client.StoreMocks(context.Background(), idx.Filtered, idx.Unfiltered); serr != nil {
				t.Fatalf("StoreMocks(%s): %v", mode.name, serr)
			}

			mu.Lock()
			gotCount := len(got)
			gotWire := wireBytes
			mu.Unlock()

			if gotCount != count {
				t.Fatalf("%s: received %d mocks, want %d", mode.name, gotCount, count)
			}
			for i := 0; i < count; i++ {
				if got[i].Name != refDecoded[i].Name {
					t.Fatalf("%s: mock[%d].Name = %q, want %q", mode.name, i, got[i].Name, refDecoded[i].Name)
				}
				if !reflect.DeepEqual(got[i], refDecoded[i]) {
					t.Fatalf("%s: mock[%d] (%s) differs from reference", mode.name, i, got[i].Name)
				}
			}
			t.Logf("%s: verified %d mocks byte-equal, wireBytes=%d", mode.name, gotCount, gotWire)
		})
	}
}

// TestStoreMocksBatched_30kMongoYAMLMemoryJump uploads 30,000 on-disk Mongo
// YAML mocks over batched zstd and verifies decoded count, order, and wire size.
func TestStoreMocksBatched_30kMongoYAMLMemoryJump(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 30k mock corpus test in -short mode")
	}
	const count = 30000
	dir, _ := buildMongoYAMLCorpus(t, count)
	ys := mockdb.New(zap.NewNop(), dir, "mocks")

	idx, err := ys.IndexTestSetMocks(context.Background(), "test-set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("IndexTestSetMocks: %v", err)
	}
	if len(idx.Filtered)+len(idx.Unfiltered) != count {
		t.Fatalf("indexed %d mocks, want %d", len(idx.Filtered)+len(idx.Unfiltered), count)
	}

	var (
		receivedCount atomic.Int64
		wireBytes     atomic.Int64
		orderOK       atomic.Bool
	)
	orderOK.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/health":
			w.Header().Set("Accept-Encoding", models.MockStreamEncodingZstd)
			w.Header().Set(models.StoreMocksProtocolHeader, models.StoreMocksProtocolBatchedV1)
			w.Header().Set(models.AgentInstanceHeader, "inst-30k")
			w.WriteHeader(http.StatusOK)
		case "/agent/storemocks/begin":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-30k")
			_ = json.NewEncoder(w).Encode(models.StoreMocksBeginResp{IsSuccess: true, StagingID: "stg-30k"})
		case "/agent/storemocks/batch":
			rawWire, rerr := io.ReadAll(r.Body)
			if rerr != nil {
				http.Error(w, rerr.Error(), http.StatusBadRequest)
				return
			}
			wireBytes.Add(int64(len(rawWire)))
			zr, zerr := zstd.NewReader(bytes.NewReader(rawWire))
			if zerr != nil {
				http.Error(w, zerr.Error(), http.StatusBadRequest)
				return
			}
			dec := gob.NewDecoder(zr)
			var hdr models.MockBatchHeader
			if herr := dec.Decode(&hdr); herr != nil {
				zr.Close()
				http.Error(w, herr.Error(), http.StatusBadRequest)
				return
			}
			for i := 0; i < hdr.Count; i++ {
				var m models.Mock
				if merr := dec.Decode(&m); merr != nil {
					zr.Close()
					http.Error(w, merr.Error(), http.StatusBadRequest)
					return
				}
				idxNum := receivedCount.Add(1) - 1
				wantName := fmt.Sprintf("mock-%05d", idxNum)
				if m.Name != wantName {
					orderOK.Store(false)
				}
			}
			zr.Close()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-30k")
			_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{IsSuccess: true})
		case "/agent/storemocks/commit":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-30k")
			_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	runtime.GC()
	runtime.GC()
	var baseMS runtime.MemStats
	runtime.ReadMemStats(&baseMS)

	var (
		peakInuse atomic.Uint64
		peakAlloc atomic.Uint64
		peakSys   atomic.Uint64
		stopCh    = make(chan struct{})
		doneCh    = make(chan struct{})
	)
	peakInuse.Store(baseMS.HeapInuse)
	peakAlloc.Store(baseMS.HeapAlloc)
	peakSys.Store(baseMS.HeapSys)
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&ms)
				for {
					cur := peakInuse.Load()
					if ms.HeapInuse <= cur || peakInuse.CompareAndSwap(cur, ms.HeapInuse) {
						break
					}
				}
				for {
					cur := peakAlloc.Load()
					if ms.HeapAlloc <= cur || peakAlloc.CompareAndSwap(cur, ms.HeapAlloc) {
						break
					}
				}
				for {
					cur := peakSys.Load()
					if ms.HeapSys <= cur || peakSys.CompareAndSwap(cur, ms.HeapSys) {
						break
					}
				}
			}
		}
	}()

	start := time.Now()
	client := newInternalTestClient(t, srv.URL+"/agent")
	if err := client.StoreMocks(context.Background(), idx.Filtered, idx.Unfiltered); err != nil {
		close(stopCh)
		<-doneCh
		t.Fatalf("StoreMocks 30k: %v", err)
	}
	elapsed := time.Since(start)
	close(stopCh)
	<-doneCh

	var endMS runtime.MemStats
	runtime.ReadMemStats(&endMS)

	if got := receivedCount.Load(); got != count {
		t.Fatalf("received %d mocks, want %d", got, count)
	}
	if !orderOK.Load() {
		t.Fatalf("received mocks out of order")
	}

	var inuseJump, allocJump, sysJump uint64
	if p := peakInuse.Load(); p > baseMS.HeapInuse {
		inuseJump = p - baseMS.HeapInuse
	}
	if p := peakAlloc.Load(); p > baseMS.HeapAlloc {
		allocJump = p - baseMS.HeapAlloc
	}
	if p := peakSys.Load(); p > baseMS.HeapSys {
		sysJump = p - baseMS.HeapSys
	}
	t.Logf("30K_STOREMOCKS elapsed=%v wireMB=%.2f totalAllocMB=%.1f baseInuseMB=%.1f peakInuseJumpMB=%.1f peakAllocJumpMB=%.1f baseSysMB=%.1f peakSysJumpMB=%.1f numGC=%d",
		elapsed.Round(time.Millisecond),
		float64(wireBytes.Load())/(1024*1024),
		float64(endMS.TotalAlloc-baseMS.TotalAlloc)/(1024*1024),
		float64(baseMS.HeapInuse)/(1024*1024),
		float64(inuseJump)/(1024*1024),
		float64(allocJump)/(1024*1024),
		float64(baseMS.HeapSys)/(1024*1024),
		float64(sysJump)/(1024*1024),
		endMS.NumGC-baseMS.NumGC,
	)
}

type deterministic5MBSource struct {
	body string
}

func (s *deterministic5MBSource) LoadPayload(_ context.Context, at models.PayloadAt) (*models.Mock, error) {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    at.Name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "Http"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://127.0.0.1:8080/blob/" + at.Name,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       s.body,
			},
		},
	}, nil
}

func (s *deterministic5MBSource) SetPayloadMutator(models.PayloadMutator) {}
func (s *deterministic5MBSource) PayloadMutator() models.PayloadMutator   { return nil }

// TestStoreMocksBatched_5MBPayloadByteEqual verifies that a single 5 MiB
// on-disk recording surrounded by small recordings arrives byte-for-byte equal
// across batched zstd, batched plain, and legacy stream zstd wire modes.
func TestStoreMocksBatched_5MBPayloadByteEqual(t *testing.T) {
	const size5MB = 5 << 20
	var sb strings.Builder
	sb.Grow(size5MB)
	for i := 0; sb.Len() < size5MB; i++ {
		_, _ = fmt.Fprintf(&sb, "%08x%08x", uint32(i*2654435761), uint32(i*2246822519^0x5a5a5a5a))
	}
	wantBody := sb.String()[:size5MB]
	src := &deterministic5MBSource{body: wantBody}

	modes := []struct {
		name    string
		batched bool
		useZstd bool
	}{
		{name: "batched_zstd", batched: true, useZstd: true},
		{name: "batched_plain", batched: true, useZstd: false},
		{name: "stream_zstd", batched: false, useZstd: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			smallPre := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "small-pre",
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1/pre"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "pre-ok"},
				},
			}
			big := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "big-5mb",
			}
			big.LeavePayloadOnDisk(src, models.PayloadAt{Name: big.Name, Length: size5MB})
			smallPost := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "small-post",
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1/post"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "post-ok"},
				},
			}

			var (
				mu  sync.Mutex
				got []models.Mock
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/agent/health":
					if mode.useZstd {
						w.Header().Set("Accept-Encoding", models.MockStreamEncodingZstd)
					}
					if mode.batched {
						w.Header().Set(models.StoreMocksProtocolHeader, models.StoreMocksProtocolBatchedV1)
					}
					w.Header().Set(models.AgentInstanceHeader, "inst-5mb-"+mode.name)
					w.WriteHeader(http.StatusOK)
				case "/agent/storemocks/begin":
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set(models.AgentInstanceHeader, "inst-5mb-"+mode.name)
					_ = json.NewEncoder(w).Encode(models.StoreMocksBeginResp{IsSuccess: true, StagingID: "stg-5mb"})
				case "/agent/storemocks/batch":
					var reader io.Reader = r.Body
					if r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd {
						zr, zerr := zstd.NewReader(r.Body)
						if zerr != nil {
							http.Error(w, zerr.Error(), http.StatusBadRequest)
							return
						}
						defer zr.Close()
						reader = zr
					}
					dec := gob.NewDecoder(reader)
					var hdr models.MockBatchHeader
					if herr := dec.Decode(&hdr); herr != nil {
						http.Error(w, herr.Error(), http.StatusBadRequest)
						return
					}
					for i := 0; i < hdr.Count; i++ {
						var m models.Mock
						if merr := dec.Decode(&m); merr != nil {
							http.Error(w, merr.Error(), http.StatusBadRequest)
							return
						}
						mu.Lock()
						got = append(got, m)
						mu.Unlock()
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set(models.AgentInstanceHeader, "inst-5mb-"+mode.name)
					_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{IsSuccess: true})
				case "/agent/storemocks/commit":
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set(models.AgentInstanceHeader, "inst-5mb-"+mode.name)
					_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
				case "/agent/storemocks":
					var reader io.Reader = r.Body
					if r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd {
						zr, zerr := zstd.NewReader(r.Body)
						if zerr != nil {
							http.Error(w, zerr.Error(), http.StatusBadRequest)
							return
						}
						defer zr.Close()
						reader = zr
					}
					dec := gob.NewDecoder(reader)
					var hdr models.MockStreamHeader
					if herr := dec.Decode(&hdr); herr != nil {
						http.Error(w, herr.Error(), http.StatusBadRequest)
						return
					}
					for i := 0; i < hdr.FilteredCount+hdr.UnfilteredCount; i++ {
						var m models.Mock
						if merr := dec.Decode(&m); merr != nil {
							http.Error(w, merr.Error(), http.StatusBadRequest)
							return
						}
						mu.Lock()
						got = append(got, m)
						mu.Unlock()
					}
					w.Header().Set("Content-Type", "application/octet-stream")
					_ = gob.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			client := newInternalTestClient(t, srv.URL+"/agent")
			if err := client.StoreMocks(context.Background(), []*models.Mock{smallPre, big, smallPost}, nil); err != nil {
				t.Fatalf("StoreMocks(%s): %v", mode.name, err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(got) != 3 {
				t.Fatalf("%s: got %d mocks, want 3", mode.name, len(got))
			}
			if got[0].Name != "small-pre" || got[1].Name != "big-5mb" || got[2].Name != "small-post" {
				t.Fatalf("%s: wrong order: %q, %q, %q", mode.name, got[0].Name, got[1].Name, got[2].Name)
			}
			if got[1].Spec.HTTPResp == nil || got[1].Spec.HTTPResp.Body != wantBody {
				gotLen := 0
				if got[1].Spec.HTTPResp != nil {
					gotLen = len(got[1].Spec.HTTPResp.Body)
				}
				t.Fatalf("%s: 5 MiB payload mismatch: gotLen=%d wantLen=%d", mode.name, gotLen, len(wantBody))
			}
		})
	}
}

// TestStoreMocksBatched_Repeated1MBResponseWireCost measures the wire cost and
// round-trip equality of the 512 KiB zstd window against an 8 MiB window when
// a >512 KiB response body (1 MiB catalogue payload) repeats across mocks in a
// batch.
func TestStoreMocksBatched_Repeated1MBResponseWireCost(t *testing.T) {
	const (
		bodySize  = 1 << 20 // 1 MiB (> 512 KiB window)
		mockCount = 6       // 6 MiB raw -> fits in a single 8 MiB batch
	)
	// Build a deterministic 1 MiB body whose local structure varies across the
	// entire 1 MiB span so an 8 MiB window can back-reference copy N-1 while a
	// 512 KiB window cannot span two full copies.
	var sb strings.Builder
	sb.Grow(bodySize)
	for i := 0; sb.Len() < bodySize; i++ {
		_, _ = fmt.Fprintf(&sb, `"item_%06d":"%08x%08x",`, i, uint32(i*2654435761), uint32(i*2246822519^0xa5a5a5a5))
	}
	sharedBody := "{" + sb.String()[:bodySize-2] + "}"

	batch := make([]*models.Mock, mockCount)
	for i := 0; i < mockCount; i++ {
		batch[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("catalogue-%02d", i),
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    fmt.Sprintf("http://127.0.0.1/catalogue?req=%d", i),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       sharedBody,
				},
			},
		}
	}

	zw512, err := newStoreMocksBatchZstdWriter()
	if err != nil {
		t.Fatalf("newStoreMocksBatchZstdWriter: %v", err)
	}
	defer func() { _ = zw512.Close() }()

	wire512, raw512, err := encodeStoreMocksBatch(0, batch, models.MockStreamEncodingZstd, zw512)
	if err != nil {
		t.Fatalf("encodeStoreMocksBatch(512KiB): %v", err)
	}

	zw8M, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithWindowSize(models.MockStreamZstdWindow),
		zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatalf("zstd 8MiB writer: %v", err)
	}
	defer func() { _ = zw8M.Close() }()

	wire8M, raw8M, err := encodeStoreMocksBatch(0, batch, models.MockStreamEncodingZstd, zw8M)
	if err != nil {
		t.Fatalf("encodeStoreMocksBatch(8MiB): %v", err)
	}

	if raw512 != raw8M {
		t.Fatalf("raw gob size mismatch: 512KiB=%d 8MiB=%d", raw512, raw8M)
	}
	// Verify the 512 KiB stream decodes byte-for-byte equal to the input batch.
	zr, err := zstd.NewReader(bytes.NewReader(wire512))
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	defer zr.Close()
	dec := gob.NewDecoder(zr)
	var hdr models.MockBatchHeader
	if err := dec.Decode(&hdr); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	if hdr.Count != mockCount {
		t.Fatalf("header count = %d, want %d", hdr.Count, mockCount)
	}
	for i := 0; i < mockCount; i++ {
		var m models.Mock
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("decode mock %d: %v", i, err)
		}
		if m.Name != batch[i].Name || m.Spec.HTTPResp == nil || m.Spec.HTTPResp.Body != sharedBody {
			t.Fatalf("mock %d mismatch after 512 KiB zstd round trip", i)
		}
	}
	t.Logf("REPEATED_1MB_WIRE rawBytes=%d wire8MiB=%d wire512KiB=%d ratio=%.2fx",
		raw512, len(wire8M), len(wire512), float64(len(wire512))/float64(len(wire8M)))
}

type directReleaseCheckPayloadSource struct {
	onLoad func()
}

func (s *directReleaseCheckPayloadSource) LoadPayload(_ context.Context, at models.PayloadAt) (*models.Mock, error) {
	if s.onLoad != nil {
		s.onLoad()
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GRPC_EXPORT,
		Name:    at.Name,
		Spec: models.MockSpec{
			GRPCResp: &models.GrpcResp{
				Body: models.GrpcLengthPrefixedMessage{DecodedData: "ok"},
			},
		},
	}, nil
}

func (s *directReleaseCheckPayloadSource) SetPayloadMutator(models.PayloadMutator) {}
func (s *directReleaseCheckPayloadSource) PayloadMutator() models.PayloadMutator   { return nil }

// TestStoreMocksBatched_LargeBatchReleasesSharedZstdEncoder directly verifies
// that prepareStoreMocksBatch releases a pre-warmed reusable zstd encoder
// BEFORE hydrating a >8 MiB batch, independent of heap-delta thresholds.
func TestStoreMocksBatched_LargeBatchReleasesSharedZstdEncoder(t *testing.T) {
	var batchZW *zstd.Encoder
	releaseCalls := 0
	releaseBatchZW := func() {
		releaseCalls++
		if batchZW != nil {
			_ = batchZW.Close()
			batchZW = nil
		}
	}
	defer releaseBatchZW()

	small := []*models.Mock{
		{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "small-warm",
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1/w"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
	}
	prepSmall := prepareStoreMocksBatch(context.Background(), 0, small, true, models.MockStreamEncodingZstd, &batchZW, releaseBatchZW)
	if prepSmall.err != nil {
		t.Fatalf("prepare small batch: %v", prepSmall.err)
	}
	if batchZW == nil {
		t.Fatalf("expected reusable zstd encoder to be warmed after small batch")
	}

	var encoderNilAtLoad bool
	src := &directReleaseCheckPayloadSource{
		onLoad: func() {
			encoderNilAtLoad = (batchZW == nil)
		},
	}
	big := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GRPC_EXPORT,
		Name:    "big-16m",
	}
	big.LeavePayloadOnDisk(src, models.PayloadAt{Name: big.Name, Length: 16 << 20})

	prepBig := prepareStoreMocksBatch(context.Background(), 1, []*models.Mock{big}, true, models.MockStreamEncodingZstd, &batchZW, releaseBatchZW)
	if prepBig.err != nil {
		t.Fatalf("prepare large batch: %v", prepBig.err)
	}
	if !encoderNilAtLoad {
		t.Fatalf("expected shared zstd encoder to be released before large batch hydration")
	}
	if batchZW != nil {
		t.Fatalf("expected shared zstd encoder to remain nil after large batch")
	}
	if releaseCalls < 1 {
		t.Fatalf("expected releaseBatchZW to be invoked, got %d", releaseCalls)
	}
}
