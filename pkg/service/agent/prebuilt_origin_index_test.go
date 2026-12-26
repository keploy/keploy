package agent

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type prebuiltOriginTestProxy struct {
	coreAgent.Proxy
	mm               *proxyPkg.MockManager
	recordedAllCalls atomic.Int64
}

func (p *prebuiltOriginTestProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, s, e time.Time) error {
	p.mm.SetMocksWithWindow(f, u, s, e)
	return nil
}
func (p *prebuiltOriginTestProxy) SetMocks(_ context.Context, f, u []*models.Mock) error {
	p.mm.SetFilteredMocks(f)
	p.mm.SetUnFilteredMocks(u)
	return nil
}
func (p *prebuiltOriginTestProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.mm.SetScopeMocks(f, u, open)
	return nil
}
func (p *prebuiltOriginTestProxy) SetScopeMocksWithReplaced(_ context.Context, f, u []*models.Mock, open bool, replaced map[string]struct{}) error {
	p.mm.SetScopeMocksWithReplaced(f, u, open, replaced)
	return nil
}
func (p *prebuiltOriginTestProxy) SetScopeOpenTest(test string) {
	p.mm.SetScopeOpenTest(test)
}
func (p *prebuiltOriginTestProxy) ServeExactPool(key string, names []string) error {
	p.mm.ServeExactPool(key, names)
	return nil
}
func (p *prebuiltOriginTestProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.mm.ServeExactTest(test, owned)
	return nil
}
func (p *prebuiltOriginTestProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return p.mm.ExactTestOutcome()
}
func (p *prebuiltOriginTestProxy) ServeExactWorker(names []string) error {
	p.mm.ServeExactWorker(names)
	return nil
}
func (p *prebuiltOriginTestProxy) SetExactMatching(on bool) bool {
	return p.mm.SetExactMatching(on)
}
func (p *prebuiltOriginTestProxy) SetRecordedAll(src func(visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	if src == nil {
		p.mm.SetRecordedAll(nil)
		return nil
	}
	p.mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		p.recordedAllCalls.Add(1)
		return src(visit)
	})
	return nil
}
func (p *prebuiltOriginTestProxy) SetRecordedAllRequestsOnly(src func(visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	if src == nil {
		p.mm.SetRecordedAllRequestsOnly(nil)
		return nil
	}
	p.mm.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		p.recordedAllCalls.Add(1)
		return src(visit)
	})
	return nil
}
func (p *prebuiltOriginTestProxy) SetPrebuiltOriginIndex(src func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState)) error {
	p.mm.SetPrebuiltOriginIndex(src)
	return nil
}
func (p *prebuiltOriginTestProxy) SetRecordedOfKind(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedOfKind(src)
	return nil
}
func (p *prebuiltOriginTestProxy) SetRecordedOfKindRequestsOnly(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedOfKindRequestsOnly(src)
	return nil
}
func (p *prebuiltOriginTestProxy) SetInboundTestRequest(req *models.TestRequest) {
	if req == nil {
		p.mm.ClearInboundOrigin()
		return
	}
	if req.Unread != "" {
		p.mm.SetInboundOrigin(nil, true)
		return
	}
	p.mm.SetInboundOrigin(nil, false)
}
func (p *prebuiltOriginTestProxy) SetAppClock(f func(time.Time) (time.Time, bool)) {
	p.mm.SetAppClock(f)
}
func (p *prebuiltOriginTestProxy) InFlightChanged() <-chan struct{}               { return make(chan struct{}) }
func (p *prebuiltOriginTestProxy) InFlightPendingProgress(bool) map[uint64]uint64 { return nil }
func (p *prebuiltOriginTestProxy) InFlightState(bool) (int, []string)             { return 0, nil }
func (p *prebuiltOriginTestProxy) Accepted() (uint64, error)                      { return 0, nil }
func (p *prebuiltOriginTestProxy) WaitAccepted(context.Context, uint64) error     { return nil }
func (p *prebuiltOriginTestProxy) ListenDrops() (models.ListenDrops, error) {
	return models.ListenDrops{}, nil
}
func (p *prebuiltOriginTestProxy) WaitPairedBytes(context.Context, uint64) error { return nil }
func (p *prebuiltOriginTestProxy) PairedBytesProgress() uint64                   { return 0 }

func makeOriginScaleHTTPMock(i int, base time.Time, spilled bool) *models.Mock {
	ts := base.Add(time.Duration(i) * time.Millisecond)
	reqTok := fmt.Sprintf("req-token-alpha-%08d", i)
	ansTok := fmt.Sprintf("ans-token-omega-%08d", i)
	body := fmt.Sprintf(`{"id":"%s","seq":%d}`, ansTok, i)
	if spilled {
		body = fmt.Sprintf(`{"id":"%s","pad":"%s"}`, ansTok, strings.Repeat("x", 10*1024))
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    fmt.Sprintf("mock-%06d", i),
		Kind:    models.HTTP,
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimePerTest,
			IsFiltered: true,
		},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(500 * time.Microsecond),
			HTTPReq: &models.HTTPReq{
				Method: "POST",
				URL:    fmt.Sprintf("http://svc.local/items/%d", i%64),
				Body:   fmt.Sprintf(`{"req":"%s","n":%d}`, reqTok, i),
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       body,
			},
		},
	}
}

// makeMultiProtocolMock produces deterministic recordings spanning 5 real
// protocols (HTTP/1.1, HTTP/2, MySQL, MongoDB, gRPC) plus undated, masked,
// binary/undecodable, and spilled (>=10 KiB) variants.
func makeMultiProtocolMock(i int, base time.Time, unfiltered bool) *models.Mock {
	ts := base.Add(time.Duration(i) * time.Millisecond)
	reqTok := fmt.Sprintf("mp-req-%08d-deadbeef", i)
	ansTok := fmt.Sprintf("mp-ans-%08d-cafebabe", i)
	lifetime := models.LifetimePerTest
	metaLifetime := models.MetadataLifetimePerTest
	if unfiltered {
		lifetime = models.LifetimeSession
		metaLifetime = models.MetadataLifetimeSession
	}
	name := fmt.Sprintf("mp-mock-%07d", i)
	if unfiltered {
		name = fmt.Sprintf("mp-unf-%07d", i)
	}
	meta := map[string]string{
		models.MetadataLifetimeKey: metaLifetime,
	}
	// Undated recording every 500th filtered mock.
	if !unfiltered && i%500 == 17 {
		ts = time.Time{}
	}
	// PII-masked recording every 300th mock.
	if i%300 == 11 {
		meta["pii_masked"] = "true"
	}
	var resTS time.Time
	if !ts.IsZero() {
		resTS = ts.Add(400 * time.Microsecond)
	}

	switch i % 5 {
	case 0: // HTTP/1.1 (including spilled and binary/unsupported encoding variants)
		hdr := map[string]string{"Content-Type": "application/json"}
		body := fmt.Sprintf(`{"answer":"%s","note":"alpha phrase %d"}`, ansTok, i)
		if i%250 == 0 {
			body = fmt.Sprintf(`{"answer":"%s","pad":"%s"}`, ansTok, strings.Repeat("p", 10*1024))
		}
		var bodySkipped, bodyUndecoded bool
		if i == 5 || i == 5005 {
			// Binary / unsupported Content-Encoding undecoded body -> exercises skippedBodies & phrase cut.
			hdr["Content-Encoding"] = "zstd"
			body = "\x28\xb5\x2f\xfd\x00\x58\x00\x00\x00binary-payload"
			bodyUndecoded = true
		}
		if i == 10 || i == 5010 {
			// Explicit skipped body -> exercises skippedBodies.
			hdr["Content-Encoding"] = "gzip"
			body = ""
			bodySkipped = true
		}
		return &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: lifetime, IsFiltered: !unfiltered},
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: resTS,
				HTTPReq: &models.HTTPReq{
					Method: "POST",
					URL:    fmt.Sprintf("http://svc.local/v1/orders/%d", i%32),
					Header: map[string]string{"X-Req-Id": reqTok},
					Body:   fmt.Sprintf(`{"orderRef":"%s"}`, reqTok),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode:    200,
					Header:        hdr,
					Body:          body,
					BodySkipped:   bodySkipped,
					BodyUndecoded: bodyUndecoded,
				},
			},
		}
	case 1: // HTTP/2
		return &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.HTTP2,
			TestModeInfo: models.TestModeInfo{Lifetime: lifetime, IsFiltered: !unfiltered},
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: resTS,
				HTTP2Req: &models.HTTP2Req{
					Method:  "POST",
					URL:     fmt.Sprintf("/h2/accounts/%d", i%16),
					Headers: map[string]string{"x-h2-req": reqTok},
					Body:    fmt.Sprintf(`{"h2req":"%s"}`, reqTok),
				},
				HTTP2Resp: &models.HTTP2Resp{
					StatusCode: 200,
					Headers:    map[string]string{"content-type": "application/json"},
					Body:       fmt.Sprintf(`{"h2ans":"%s"}`, ansTok),
				},
			},
		}
	case 2: // MySQL
		rowVal := ansTok
		if i%250 == 2 {
			rowVal = ansTok + " " + strings.Repeat("m", 10*1024)
		}
		return &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.MySQL,
			TestModeInfo: models.TestModeInfo{Lifetime: lifetime, IsFiltered: !unfiltered},
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: resTS,
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 32, SequenceID: 0},
							Type:   "COM_QUERY",
						},
						Message: &mysql.QueryPacket{
							Command: 3,
							Query:   fmt.Sprintf("SELECT id FROM orders WHERE ext_ref = '%s'", reqTok),
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 32, SequenceID: 1},
							Type:   "ResultSet",
						},
						Message: &mysql.TextResultSet{
							Columns: []*mysql.ColumnDefinition41{{Name: "id", Type: 0xfd}},
							Rows: []*mysql.TextRow{{
								Values: []mysql.ColumnEntry{{Name: "id", Value: rowVal}},
							}},
						},
					},
				}},
			},
		}
	case 3: // MongoDB (including spilled >=10 KiB response)
		ansSec := fmt.Sprintf(`{"ok":1,"cursor":{"firstBatch":[{"_id":"%s"}]}}`, ansTok)
		if i%250 == 3 {
			ansSec = fmt.Sprintf(`{"ok":1,"doc":"%s","pad":"%s"}`, ansTok, strings.Repeat("g", 10*1024))
		}
		return &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.Mongo,
			TestModeInfo: models.TestModeInfo{Lifetime: lifetime, IsFiltered: !unfiltered},
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: resTS,
				MongoRequests: []models.MongoRequest{{
					Message: &models.MongoOpMessage{
						Sections: []string{fmt.Sprintf(`{"find":"items","filter":{"ref":"%s"}}`, reqTok)},
					},
				}},
				MongoResponses: []models.MongoResponse{{
					Message: &models.MongoOpMessage{
						Sections: []string{ansSec},
					},
				}},
			},
		}
	default: // gRPC (including spilled >=10 KiB payload)
		respData := fmt.Sprintf(`{"grpcAns":"%s"}`, ansTok)
		if i%250 == 4 {
			respData = fmt.Sprintf(`{"grpcAns":"%s","pad":"%s"}`, ansTok, strings.Repeat("r", 10*1024))
		}
		return &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.GRPC_EXPORT,
			TestModeInfo: models.TestModeInfo{Lifetime: lifetime, IsFiltered: !unfiltered},
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: resTS,
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/orders.Service/Get"}},
					Body: models.GrpcLengthPrefixedMessage{
						DecodedData: fmt.Sprintf(`{"grpcReq":"%s"}`, reqTok),
					},
				},
				GRPCResp: &models.GrpcResp{
					Body: models.GrpcLengthPrefixedMessage{
						DecodedData: respData,
					},
				},
			},
		}
	}
}

func ingestViaStagedBatches(t *testing.T, a *Agent, filtered, unfiltered []*models.Mock, batchSize int) {
	t.Helper()
	ctx := context.Background()
	stagingID, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{
		FilteredCount:   len(filtered),
		UnfilteredCount: len(unfiltered),
	})
	if err != nil {
		t.Fatalf("BeginStoreMocks: %v", err)
	}
	all := make([]*models.Mock, 0, len(filtered)+len(unfiltered))
	all = append(all, filtered...)
	all = append(all, unfiltered...)
	seq := 0
	for off := 0; off < len(all); off += batchSize {
		end := off + batchSize
		if end > len(all) {
			end = len(all)
		}
		chunk := all[off:end]
		var buf bytes.Buffer
		enc := gob.NewEncoder(&buf)
		for _, m := range chunk {
			if err := enc.Encode(m); err != nil {
				t.Fatalf("encode batch %d: %v", seq, err)
			}
		}
		if _, err := a.StoreMocksBatch(ctx, stagingID, seq, models.MockBatchHeader{
			Seq:   seq,
			Count: len(chunk),
		}, gob.NewDecoder(&buf)); err != nil {
			t.Fatalf("StoreMocksBatch seq=%d: %v", seq, err)
		}
		seq++
	}
	if err := a.CommitStoreMocks(ctx, stagingID); err != nil {
		t.Fatalf("CommitStoreMocks: %v", err)
	}
}

func closeAgentDiskMocks(a *Agent) {
	if v, ok := a.clientMocks.Load(uint64(0)); ok {
		if st, _ := v.(*ClientMockStorage); st != nil {
			if st.diskMocks != nil {
				_ = st.diskMocks.Close()
			}
			if st.unfilteredDisk != nil {
				_ = st.unfilteredDisk.Close()
			}
		}
	}
}

// buildOldScanSnapshot builds the reference origin index strictly through the
// old RangeAllRecordedSetRequestsOnly full-set scan path (with no pre-built
// index wired) so tests can compare old vs new bit-for-bit.
func buildOldScanSnapshot(t *testing.T, a *Agent) (*integrations.OriginIndexSnapshot, integrations.MockMemDb) {
	t.Helper()
	mmOld := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mmOld.Close() })
	mmOld.SetRecordedAll(a.allRecordedForOriginIndex())
	mmOld.SetRecordedAllRequestsOnly(a.allRecordedRequestsOnly())
	mmOld.SetPrebuiltOriginIndex(nil)
	mmOld.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mmOld.ServeExactPool(models.PoolKeyNone, nil)
	ksOld, _, _ := integrations.DynamicValOriginIndex(mmOld)
	optsOld := integrations.DynamicValOptions(mmOld, time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	if optsOld.IndexIncomplete {
		t.Fatal("old scan origin index unexpectedly incomplete")
	}
	if ksOld == nil {
		// DynamicValOriginIndex returns ksOld even when skippedBodies > 0? No, it returns nil only if incomplete/unread.
		// Verify via optsOld directly when skippedBodies is non-empty.
		t.Fatal("old scan KnownSet is nil")
	}
	return nil, mmOld
}

// TestPrebuiltOriginIndex_FirstUnknownCallZeroDiskDecodesAt10k proves that
// with 10,000 recordings parked on disk, the first unknown call's
// DynamicValOptions lookup does NOT re-read or decode the 10,000 recordings
// from DiskMocks (0 RangeAll calls, sub-millisecond lookup) while still
// reporting exact answer/request origin membership.
func TestPrebuiltOriginIndex_FirstUnknownCallZeroDiskDecodesAt10k(t *testing.T) {
	const count = 10_000
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	p := &prebuiltOriginTestProxy{mm: mm}
	cfg := &config.Config{}
	cfg.Test.StrictMockWindow = true
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
	defer closeAgentDiskMocks(a)

	ingestStart := time.Now()
	streamMocksViaPipe(t, a, count, 0, func(i int) *models.Mock {
		return makeOriginScaleHTTPMock(i, base, i%250 == 0)
	}, nil)
	ingestElapsed := time.Since(ingestStart)

	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		t.Fatal("clientMocks missing after StoreMocksStream")
	}
	st := v.(*ClientMockStorage)
	if st.diskMocks == nil || st.diskMocks.Len() != count {
		t.Fatalf("expected %d mocks on disk, got disk=%v", count, st.diskMocks)
	}

	if err := a.UpdateMockParams(context.Background(), models.MockFilterParams{
		AfterTime:  models.BaseTime,
		BeforeTime: time.Now(),
		Exact:      &models.ExactServing{Stage: true},
	}); err != nil {
		t.Fatalf("UpdateMockParams: %v", err)
	}

	callsBefore := p.recordedAllCalls.Load()
	t0 := time.Now()
	opts := integrations.DynamicValOptions(mm, base.Add(time.Hour))
	firstCallElapsed := time.Since(t0)
	deltaCalls := p.recordedAllCalls.Load() - callsBefore

	t.Logf("10k StoreMocksStream=%v firstUnknownCall=%v recordedAllCalls=%d spilled=%d",
		ingestElapsed, firstCallElapsed, deltaCalls, st.diskMocks.SpilledResponses())

	if opts.IndexIncomplete {
		t.Fatalf("expected complete origin index, got IndexIncomplete=true")
	}
	if !opts.IsKnownValue("ans-token-omega-00000000") || !opts.IsKnownValue("ans-token-omega-00009999") {
		t.Fatalf("missing recorded answer tokens in origin index")
	}
	if opts.IsKnownValue("req-token-alpha-00000000") || !opts.IsKnownRecordedValue("req-token-alpha-00000000") {
		t.Fatalf("request-only token origin mismatch")
	}
	if deltaCalls != 0 {
		t.Fatalf("first unknown call scanned RangeAll %d times, want 0 (prebuilt during ingest)", deltaCalls)
	}
	if firstCallElapsed > 5*time.Millisecond {
		t.Fatalf("first unknown call origin index took %v, want <= 5ms", firstCallElapsed)
	}
}

// TestPrebuiltOriginIndex_ConditionA_OldEqualsNewMultiProtocolAnd100k proves
// value-for-value and bit-for-bit frozen KnownSet equality between the old
// full-set RangeAll scan and the new pre-built origin index across 5 protocols
// (HTTP/1.1, HTTP/2, MySQL, MongoDB, gRPC), including undated, masked, binary/
// undecodable, and spilled (>=10 KiB) bodies, on StoreMocks, StoreMocksStream,
// StoreMocksBatch/CommitStoreMocks, and a 100,000-recording set.
func TestPrebuiltOriginIndex_ConditionA_OldEqualsNewMultiProtocolAnd100k(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	verifyOldEqualsNew := func(t *testing.T, a *Agent, p *prebuiltOriginTestProxy, mmNew *proxyPkg.MockManager, sampleIndices []int, checkUnfIdx []int) {
		t.Helper()
		if err := a.UpdateMockParams(context.Background(), models.MockFilterParams{
			AfterTime:  models.BaseTime,
			BeforeTime: time.Now(),
			Exact:      &models.ExactServing{Stage: true},
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}

		// New path (prebuilt) must do ZERO RangeAll scans.
		callsBefore := p.recordedAllCalls.Load()
		tNew := time.Now()
		newKS, _, newComplete := integrations.DynamicValOriginIndex(mmNew)
		newElapsed := time.Since(tNew)
		newOpts := integrations.DynamicValOptions(mmNew, base.Add(48*time.Hour))
		if got := p.recordedAllCalls.Load() - callsBefore; got != 0 {
			t.Fatalf("prebuilt path triggered %d RangeAll scans, want 0", got)
		}

		// Old path (full RangeAllRequestsOnly scan, no prebuilt index).
		_, mmOld := buildOldScanSnapshot(t, a)
		tOld := time.Now()
		oldKS, _, oldComplete := integrations.DynamicValOriginIndex(mmOld)
		oldElapsed := time.Since(tOld)
		oldOpts := integrations.DynamicValOptions(mmOld, base.Add(48*time.Hour))

		t.Logf("oldScan=%v prebuilt=%v newComplete=%v oldComplete=%v skippedNew=%d skippedOld=%d",
			oldElapsed, newElapsed, newComplete, oldComplete, len(newOpts.SkippedBodies), len(oldOpts.SkippedBodies))

		if newOpts.IndexIncomplete != oldOpts.IndexIncomplete {
			t.Fatalf("IndexIncomplete mismatch: new=%v old=%v", newOpts.IndexIncomplete, oldOpts.IndexIncomplete)
		}
		if newComplete != oldComplete {
			t.Fatalf("DynamicValOriginIndex complete mismatch: new=%v old=%v", newComplete, oldComplete)
		}
		if !newKS.EqualFrozen(oldKS) {
			no, nr := newKS.HashCount()
			oo, or := oldKS.HashCount()
			t.Fatalf("frozen KnownSet mismatch: new(outside=%d,recorded=%d,cut=%q) != old(outside=%d,recorded=%d,cut=%q)",
				no, nr, newKS.PhraseCutReason(), oo, or, oldKS.PhraseCutReason())
		}
		if len(newOpts.SkippedBodies) == 0 || len(oldOpts.SkippedBodies) == 0 {
			t.Fatalf("expected non-empty SkippedBodies from binary/undecodable/skipped fixtures: new=%v old=%v", newOpts.SkippedBodies, oldOpts.SkippedBodies)
		}
		// Compare skippedBodies sets (same mock names, order may reflect stream vs resident-first).
		gotSkipped := append([]string(nil), newOpts.SkippedBodies...)
		wantSkipped := append([]string(nil), oldOpts.SkippedBodies...)
		sort.Strings(gotSkipped)
		sort.Strings(wantSkipped)
		if strings.Join(gotSkipped, ",") != strings.Join(wantSkipped, ",") {
			t.Fatalf("SkippedBodies mismatch: new=%v old=%v", gotSkipped, wantSkipped)
		}

		// Value-for-value checks across sampled indices (all 5 protocols + undated + masked + spilled).
		checkToks := func(idx int) {
			reqTok := fmt.Sprintf("mp-req-%08d-deadbeef", idx)
			ansTok := fmt.Sprintf("mp-ans-%08d-cafebabe", idx)
			for _, tok := range []string{reqTok, ansTok, "never-recorded-sentinel-xyz987654"} {
				if newOpts.IsKnownValue(tok) != oldOpts.IsKnownValue(tok) {
					t.Fatalf("idx=%d tok=%q IsKnownValue mismatch: new=%v old=%v", idx, tok, newOpts.IsKnownValue(tok), oldOpts.IsKnownValue(tok))
				}
				if newOpts.IsKnownRecordedValue(tok) != oldOpts.IsKnownRecordedValue(tok) {
					t.Fatalf("idx=%d tok=%q IsKnownRecordedValue mismatch: new=%v old=%v", idx, tok, newOpts.IsKnownRecordedValue(tok), oldOpts.IsKnownRecordedValue(tok))
				}
				if newOpts.IsKnownRecordedPhrase(tok) != oldOpts.IsKnownRecordedPhrase(tok) {
					t.Fatalf("idx=%d tok=%q IsKnownRecordedPhrase mismatch: new=%v old=%v", idx, tok, newOpts.IsKnownRecordedPhrase(tok), oldOpts.IsKnownRecordedPhrase(tok))
				}
			}
			// Binary/undecodable HTTP mocks (idx 5, 10, 5005, 5010) have skipped answer body, so only non-skipped answers are known.
			if idx != 5 && idx != 10 && idx != 5005 && idx != 5010 {
				if !newOpts.IsKnownValue(ansTok) {
					t.Fatalf("idx=%d expected answer %q to be known FromOutside", idx, ansTok)
				}
			}
			if newOpts.IsKnownValue(reqTok) {
				t.Fatalf("idx=%d expected request-only %q NOT FromOutside", idx, reqTok)
			}
			if !newOpts.IsKnownRecordedValue(reqTok) {
				t.Fatalf("idx=%d expected request-only %q in InRecordedSet", idx, reqTok)
			}
		}
		for _, idx := range sampleIndices {
			checkToks(idx)
		}
		for _, idx := range checkUnfIdx {
			checkToks(idx)
		}
	}

	t.Run("StoreMocks_in_memory_5_protocols", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &prebuiltOriginTestProxy{mm: mm}
		a := New(zap.NewNop(), nil, p, nil, nil, &config.Config{})
		defer closeAgentDiskMocks(a)

		filtered := make([]*models.Mock, 600)
		for i := range filtered {
			filtered[i] = makeMultiProtocolMock(i, base, false)
		}
		unfiltered := make([]*models.Mock, 50)
		for i := range unfiltered {
			unfiltered[i] = makeMultiProtocolMock(1000+i, base, true)
		}
		if err := a.StoreMocks(context.Background(), filtered, unfiltered); err != nil {
			t.Fatalf("StoreMocks: %v", err)
		}
		verifyOldEqualsNew(t, a, p, mm, []int{0, 1, 2, 3, 4, 5, 11, 17, 250, 252, 253, 254, 517, 599}, []int{1000, 1025, 1049})
	})

	t.Run("StoreMocksBatch_CommitStoreMocks_5_protocols", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &prebuiltOriginTestProxy{mm: mm}
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)
		defer closeAgentDiskMocks(a)

		filtered := make([]*models.Mock, 600)
		for i := range filtered {
			filtered[i] = makeMultiProtocolMock(i, base, false)
		}
		unfiltered := make([]*models.Mock, 80)
		for i := range unfiltered {
			unfiltered[i] = makeMultiProtocolMock(2000+i, base, true)
		}
		ingestViaStagedBatches(t, a, filtered, unfiltered, 128)
		verifyOldEqualsNew(t, a, p, mm, []int{0, 1, 2, 3, 4, 5, 11, 17, 250, 252, 253, 254, 517, 599}, []int{2000, 2040, 2079})
	})

	t.Run("100k_multi_protocol_set_old_equals_new", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping 100k equivalence test in -short mode")
		}
		const (
			filteredCount   = 98_000
			unfilteredCount = 2_000
		)
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &prebuiltOriginTestProxy{mm: mm}
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)
		defer closeAgentDiskMocks(a)

		tIngest := time.Now()
		streamMocksViaPipe(t, a, filteredCount, unfilteredCount,
			func(i int) *models.Mock { return makeMultiProtocolMock(i, base, false) },
			func(i int) *models.Mock { return makeMultiProtocolMock(filteredCount+i, base, true) },
		)
		t.Logf("100k multi-protocol StoreMocksStream took %v", time.Since(tIngest))
		verifyOldEqualsNew(t, a, p, mm,
			[]int{0, 1, 2, 3, 4, 5, 11, 17, 250, 5005, 25000, 50017, 75253, 97999},
			[]int{98000, 99000, 99999},
		)
	})
}

// TestPrebuiltOriginIndex_ConditionB_NonAddPathsAndFailClosed covers:
//  1. Resident-only mocks (StoreMocks, never through DiskMocks.Add).
//  2. Undated mocks in StoreMocksStream (not EligibleForDisk -> resident).
//  3. mock replay via stageScopeForTest (SetScopeMocksWithReplaced).
//  4. Carry-over mocks loaded from earlier test windows.
//  5. Missing/failed/unfrozen index -> "incomplete", never silently less.
func TestPrebuiltOriginIndex_ConditionB_NonAddPathsAndFailClosed(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("undated_resident_and_carryover_and_mock_replay", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &prebuiltOriginTestProxy{mm: mm}
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)
		defer closeAgentDiskMocks(a)

		undatedAns := "undated-ans-token-77889900"
		carryAns := "carry-ans-token-11223344"
		replayAns := "replay-ans-token-55667788"

		mkUndated := &models.Mock{
			Version: models.GetVersion(), Name: "mock-undated", Kind: models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/undated"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"u":"` + undatedAns + `"}`},
			},
		}
		mkCarry := &models.Mock{
			Version: models.GetVersion(), Name: "mock-carry", Kind: models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: base.Add(1 * time.Second),
				ResTimestampMock: base.Add(1*time.Second + 10*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/carry"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"c":"` + carryAns + `"}`},
			},
		}
		mkReplay := &models.Mock{
			Version: models.GetVersion(), Name: "mock-replay-t2", Kind: models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: base.Add(10 * time.Second),
				ResTimestampMock: base.Add(10*time.Second + 10*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/replay"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"r":"` + replayAns + `"}`},
			},
		}

		ingestViaStagedBatches(t, a, []*models.Mock{mkUndated, mkCarry, mkReplay}, nil, 2)

		// Verify mock-undated stayed resident (never passed through DiskMocks.Add).
		v, _ := a.clientMocks.Load(uint64(0))
		st := v.(*ClientMockStorage)
		if len(st.filtered) != 1 || st.filtered[0].Name != "mock-undated" {
			t.Fatalf("expected mock-undated to stay resident in storage.filtered, got %d", len(st.filtered))
		}

		// Stage directly via mock replay's stageScopeForTest (no prior UpdateMockParams!).
		a.exactMatching.Store(true)
		mm.SetExactMatching(true)
		if err := a.stageScopeForTest(ctx, "test-2", []string{"mock-replay-t2"}, true); err != nil {
			t.Fatalf("stageScopeForTest open: %v", err)
		}

		callsBefore := p.recordedAllCalls.Load()
		opts := integrations.DynamicValOptions(mm, base.Add(20*time.Second))
		if p.recordedAllCalls.Load()-callsBefore != 0 {
			t.Fatalf("mock replay triggered RangeAll scan despite prebuilt origin index")
		}
		if opts.IndexIncomplete {
			t.Fatal("mock replay origin index unexpectedly incomplete")
		}
		for _, tok := range []string{undatedAns, carryAns, replayAns} {
			if !opts.IsKnownValue(tok) {
				t.Fatalf("mock replay prebuilt origin index missed %q", tok)
			}
		}

		// Close scope and verify index stays valid across scope transitions.
		if err := a.stageScopeForTest(ctx, "", nil, false); err != nil {
			t.Fatalf("stageScopeForTest close: %v", err)
		}
		optsAfter := integrations.DynamicValOptions(mm, base.Add(25*time.Second))
		if optsAfter.IndexIncomplete || !optsAfter.IsKnownValue(undatedAns) || !optsAfter.IsKnownValue(carryAns) {
			t.Fatal("prebuilt origin index lost entries after mock replay scope close")
		}
	})

	t.Run("incomplete_and_fallback_never_silently_partial", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		// 1. Prebuilt provider explicitly reporting PrebuiltOriginIndexIncomplete -> must fail closed.
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return nil, integrations.PrebuiltOriginIndexIncomplete
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, nil)
		opts := integrations.DynamicValOptions(mm, base)
		if !opts.IndexIncomplete {
			t.Fatal("expected IndexIncomplete=true when prebuilt provider reports PrebuiltOriginIndexIncomplete")
		}

		// 2. Aborted builder snapshot -> must report Incomplete and fail closed.
		b := integrations.NewOriginIndexBuilder()
		b.AddMock(makeOriginScaleHTTPMock(1, base, false), "m1")
		b.Abort()
		snap, ok := b.Snapshot()
		if !ok || !snap.Incomplete() || snap.KnownSet() != nil {
			t.Fatalf("aborted builder must yield incomplete snapshot with nil KnownSet")
		}
		mm.ResetForReplaySession()
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return snap, integrations.PrebuiltOriginIndexReady
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, nil)
		opts2 := integrations.DynamicValOptions(mm, base)
		if !opts2.IndexIncomplete {
			t.Fatal("expected IndexIncomplete=true for aborted snapshot, never partial index")
		}

		// 3. Replacing SetRecordedAll without calling SetPrebuiltOriginIndex must
		// clear the previous prebuilt source rather than silently returning stale data.
		freshTok := "fresh-set-recorded-all-token-9988"
		mm.ResetForReplaySession()
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return snap, integrations.PrebuiltOriginIndexReady
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			m := &models.Mock{
				Version: models.GetVersion(), Name: "fresh-1", Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/fresh"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"f":"` + freshTok + `"}`},
				},
			}
			visit(m.Name, func() (*models.Mock, error) { return m, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, nil)
		opts3 := integrations.DynamicValOptions(mm, base)
		if opts3.IndexIncomplete || !opts3.IsKnownValue(freshTok) {
			t.Fatalf("SetRecordedAll must clear stale prebuilt source and fall back cleanly (incomplete=%v known=%v)", opts3.IndexIncomplete, opts3.IsKnownValue(freshTok))
		}
	})
}

// TestPrebuiltOriginIndex_ConditionC_SetAThenSetBZeroLeak verifies that after
// Set A is replaced by ResetForReplaySession + Set B, NOTHING from Set A
// remains in the prebuilt origin index or dynamicValSetCache.
func TestPrebuiltOriginIndex_ConditionC_SetAThenSetBZeroLeak(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	p := &prebuiltOriginTestProxy{mm: mm}
	cfg := &config.Config{}
	cfg.Test.StrictMockWindow = true
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
	defer closeAgentDiskMocks(a)

	setAAns := "setA-only-answer-token-aaaa1111"
	setAReq := "setA-only-request-token-aaaa2222"
	setBAns := "setB-only-answer-token-bbbb1111"
	setBReq := "setB-only-request-token-bbbb2222"

	mkA := &models.Mock{
		Version: models.GetVersion(), Name: "mock-1", Kind: models.HTTP,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/a", Body: `{"r":"` + setAReq + `"}`},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"a":"` + setAAns + `"}`},
		},
	}
	mkB := &models.Mock{
		Version: models.GetVersion(), Name: "mock-1", Kind: models.HTTP,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			ReqTimestampMock: base.Add(time.Hour),
			ResTimestampMock: base.Add(time.Hour + time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/b", Body: `{"r":"` + setBReq + `"}`},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"b":"` + setBAns + `"}`},
		},
	}

	// Stage Set A via StoreMocksStream.
	streamMocksViaPipe(t, a, 1, 0, func(int) *models.Mock { return mkA }, nil)
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: time.Now(),
		Exact: &models.ExactServing{Stage: true},
	}); err != nil {
		t.Fatalf("stage Set A: %v", err)
	}
	optsA := integrations.DynamicValOptions(mm, base.Add(time.Minute))
	if optsA.IndexIncomplete || !optsA.IsKnownValue(setAAns) || !optsA.IsKnownRecordedValue(setAReq) {
		t.Fatal("Set A prebuilt origin index missing Set A tokens")
	}

	// Reset between Set A and Set B: must fail closed (zero Set A leak).
	mm.ResetForReplaySession()
	mm.ServeExactPool(models.PoolKeyNone, nil)
	optsGap := integrations.DynamicValOptions(mm, base.Add(2*time.Minute))
	if !optsGap.IndexIncomplete {
		t.Fatal("between ResetForReplaySession and Set B staging must be IndexIncomplete")
	}

	// Stage Set B via staged batched upload.
	ingestViaStagedBatches(t, a, []*models.Mock{mkB}, nil, 1)
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: time.Now(),
		Exact: &models.ExactServing{Stage: true},
	}); err != nil {
		t.Fatalf("stage Set B: %v", err)
	}

	callsBefore := p.recordedAllCalls.Load()
	optsB := integrations.DynamicValOptions(mm, base.Add(2*time.Hour))
	if p.recordedAllCalls.Load()-callsBefore != 0 {
		t.Fatalf("Set B triggered RangeAll scan")
	}
	if optsB.IndexIncomplete {
		t.Fatal("Set B origin index unexpectedly incomplete")
	}
	if !optsB.IsKnownValue(setBAns) || !optsB.IsKnownRecordedValue(setBReq) {
		t.Fatal("Set B missing its own tokens")
	}
	if optsB.IsKnownValue(setAAns) || optsB.IsKnownRecordedValue(setAAns) || optsB.IsKnownRecordedValue(setAReq) {
		t.Fatal("Set A token leaked into Set B origin index")
	}
}

// TestPrebuiltOriginIndex_ConditionDE_RetainedMemoryAndIngestTimeWithoutUnknownCall
// measures exact retained frozen origin-index heap bytes and ingest wall time
// at 1,000 / 10,000 / 30,000 recordings WITHOUT any unknown call ever arriving.
func TestPrebuiltOriginIndex_ConditionDE_RetainedMemoryAndIngestTimeWithoutUnknownCall(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 1k/10k/30k memory measurement in -short mode")
	}
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	for _, n := range []int{1_000, 10_000, 30_000} {
		t.Run(fmt.Sprintf("n_%d", n), func(t *testing.T) {
			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			p := &prebuiltOriginTestProxy{mm: mm}
			cfg := &config.Config{}
			cfg.Test.StrictMockWindow = true
			a := New(zap.NewNop(), nil, p, nil, nil, cfg)
			defer closeAgentDiskMocks(a)

			beforeMS := readMemAfterGC()
			t0 := time.Now()
			streamMocksViaPipe(t, a, n, 0, func(i int) *models.Mock {
				return makeMultiProtocolMock(i, base, false)
			}, nil)
			ingestDur := time.Since(t0)

			// Measure exact frozen KnownSet backing-slice bytes and post-GC
			// HeapAlloc delta WITHOUT mutating staged MockManager trees.
			withIdxMS := readMemAfterGC()
			v, _ := a.clientMocks.Load(uint64(0))
			st := v.(*ClientMockStorage)
			outCnt, recCnt := st.originIdx.KnownSet().HashCount()
			exactBytes := st.originIdx.KnownSet().FrozenBytes()
			st.mu.Lock()
			st.originIdx = nil
			st.mu.Unlock()
			mm.SetPrebuiltOriginIndex(nil)
			mm.ResetForReplaySession()
			withoutIdxMS := readMemAfterGC()

			var totalHeld int64
			if withIdxMS.HeapAlloc > beforeMS.HeapAlloc {
				totalHeld = int64(withIdxMS.HeapAlloc - beforeMS.HeapAlloc)
			}
			var heapDeltaAfterReset int64
			if withIdxMS.HeapAlloc > withoutIdxMS.HeapAlloc {
				heapDeltaAfterReset = int64(withIdxMS.HeapAlloc - withoutIdxMS.HeapAlloc)
			}
			t.Logf("n=%d ingest=%v totalHeld=%.2fMiB originIdxExact=%.2fMiB (%.1fB/mock) afterResetDelta=%.2fMiB hashes(out=%d,rec=%d)",
				n, ingestDur, float64(totalHeld)/(1<<20), float64(exactBytes)/(1<<20), float64(exactBytes)/float64(n), float64(heapDeltaAfterReset)/(1<<20), outCnt, recCnt)

			// Sanity bound: frozen fingerprint-only KnownSet must stay compact
			// even at 30,000 multi-protocol recordings (well below 12 MiB).
			if exactBytes > 12<<20 {
				t.Fatalf("n=%d frozen origin index exact bytes = %.2f MiB, exceeds 12 MiB ceiling", n, float64(exactBytes)/(1<<20))
			}
		})
	}
}

// TestPrebuiltOriginIndex_ConditionF_EarlyTestWaitsOrGetsIncompleteNeverHalfIndex
// proves that a test arriving while the index is still building NEVER observes
// a half-built index: it either waits until Freeze finishes (getting the whole
// index) or receives IndexIncomplete=true.
func TestPrebuiltOriginIndex_ConditionF_EarlyTestWaitsOrGetsIncompleteNeverHalfIndex(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("builder_wait_and_snapshot_barrier", func(t *testing.T) {
		const totalMocks = 500
		b := integrations.NewOriginIndexBuilder()

		// Add first half, leaving second half not yet added.
		for i := 0; i < totalMocks/2; i++ {
			b.AddMock(makeOriginScaleHTTPMock(i, base, false), "")
		}

		// Non-blocking Snapshot before Freeze MUST return (nil, false), never half index.
		if snap, ok := b.Snapshot(); ok || snap != nil {
			t.Fatalf("Snapshot before Freeze returned (%v, %v), want (nil, false)", snap, ok)
		}

		// Timed-out Wait before Freeze MUST return (nil, false).
		shortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		defer cancel()
		if snap, ok := b.Wait(shortCtx); ok || snap != nil {
			t.Fatalf("Wait before Freeze returned (%v, %v), want (nil, false)", snap, ok)
		}

		// Concurrent callers wired to a waiting provider block until Freeze
		// finishes, then every single one sees BOTH mock 0 AND mock 499.
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			snap, ok := b.Wait(context.Background())
			if !ok || snap == nil || !snap.Ready() || snap.Incomplete() {
				return nil, integrations.PrebuiltOriginIndexIncomplete
			}
			return snap, integrations.PrebuiltOriginIndexReady
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, nil)

		const workers = 16
		var started sync.WaitGroup
		started.Add(workers)
		var done sync.WaitGroup
		done.Add(workers)
		errs := make(chan error, workers)

		for w := 0; w < workers; w++ {
			go func() {
				defer done.Done()
				started.Done()
				opts := integrations.DynamicValOptions(mm, base.Add(time.Hour))
				if opts.IndexIncomplete {
					errs <- fmt.Errorf("waiter got IndexIncomplete after Freeze")
					return
				}
				if !opts.IsKnownValue("ans-token-omega-00000000") || !opts.IsKnownValue("ans-token-omega-00000499") {
					errs <- fmt.Errorf("waiter observed half-built index")
					return
				}
			}()
		}

		started.Wait()
		// Finish adding remaining mocks and freeze.
		for i := totalMocks / 2; i < totalMocks; i++ {
			b.AddMock(makeOriginScaleHTTPMock(i, base, false), "")
		}
		b.Freeze()

		done.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	})

	t.Run("mid_staged_upload_never_exposes_half_set", func(t *testing.T) {
		ctx := context.Background()
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &prebuiltOriginTestProxy{mm: mm}
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)
		defer closeAgentDiskMocks(a)

		// Start a 2-batch upload and upload ONLY batch 0 (half of Set B).
		stagingID, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 2})
		if err != nil {
			t.Fatalf("BeginStoreMocks: %v", err)
		}
		m0 := makeOriginScaleHTTPMock(0, base, false)
		m1 := makeOriginScaleHTTPMock(1, base, false)
		var buf0 bytes.Buffer
		if err := gob.NewEncoder(&buf0).Encode(m0); err != nil {
			t.Fatalf("encode m0: %v", err)
		}
		if _, err := a.StoreMocksBatch(ctx, stagingID, 0, models.MockBatchHeader{Seq: 0, Count: 1}, gob.NewDecoder(&buf0)); err != nil {
			t.Fatalf("StoreMocksBatch 0: %v", err)
		}

		// Before CommitStoreMocks: proxy sees NO half-uploaded index -> IndexIncomplete.
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, nil)
		optsMid := integrations.DynamicValOptions(mm, base.Add(time.Hour))
		if !optsMid.IndexIncomplete {
			t.Fatal("expected IndexIncomplete before CommitStoreMocks finishes")
		}

		// Complete batch 1 + commit + stage -> complete frozen index with BOTH m0 & m1.
		var buf1 bytes.Buffer
		if err := gob.NewEncoder(&buf1).Encode(m1); err != nil {
			t.Fatalf("encode m1: %v", err)
		}
		if _, err := a.StoreMocksBatch(ctx, stagingID, 1, models.MockBatchHeader{Seq: 1, Count: 1}, gob.NewDecoder(&buf1)); err != nil {
			t.Fatalf("StoreMocksBatch 1: %v", err)
		}
		if err := a.CommitStoreMocks(ctx, stagingID); err != nil {
			t.Fatalf("CommitStoreMocks: %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: time.Now(),
			Exact: &models.ExactServing{Stage: true},
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}
		optsFull := integrations.DynamicValOptions(mm, base.Add(time.Hour))
		if optsFull.IndexIncomplete || !optsFull.IsKnownValue("ans-token-omega-00000000") || !optsFull.IsKnownValue("ans-token-omega-00000001") {
			t.Fatal("expected complete frozen index after CommitStoreMocks")
		}
	})
}

// TestPrebuiltOriginIndex_LargeDocuments60x550KB verifies the byte-heavy
// workload (60 large ~550 KB MongoDB write recordings, ~33 MB total):
//  1. Pre-built index equals the old full-set scan bit-for-bit (EqualFrozen).
//  2. First unknown call resolves in <= 5 ms with 0 RangeAll scans.
//  3. Ingest wall time stays fast without blowing up agent start time.
func TestPrebuiltOriginIndex_LargeDocuments60x550KB(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 60x550KB large-document test in -short mode")
	}
	const numDocs = 60
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Build realistic ~550 KB JSON/BSON-text Mongo insert payloads with
	// repeated keys, camelCase identifiers, UUIDs, timestamps, and unique refs.
	buildLargeMongoMock := func(i int) *models.Mock {
		ts := base.Add(time.Duration(i) * time.Second)
		var sb strings.Builder
		sb.Grow(560 * 1024)
		fmt.Fprintf(&sb, `{"insert":"audits","documents":[{"_id":"large-req-%04d-000000000000","externalId":"ext-%04d","createdAt":"2026-12-24T10:00:%02dZ","items":[`, i, i, i%60)
		for j := 0; j < 2800; j++ {
			if j > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"endpoint":"https://svc.internal/v1/items/%d","entityType":"WarehouseItem","description":"order entry payload record alpha beta gamma %d","itemRef":"item-%04d-%04d"}`, j%50, j, i, j)
		}
		sb.WriteString(`]}]}`)
		ansTok := fmt.Sprintf("large-ans-%04d-cafebabe0000", i)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("large-mongo-%03d", i),
			Kind:    models.Mongo,
			TestModeInfo: models.TestModeInfo{
				Lifetime:   models.LifetimePerTest,
				IsFiltered: true,
			},
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(2 * time.Millisecond),
				MongoRequests: []models.MongoRequest{{
					Message: &models.MongoOpMessage{
						Sections: []string{sb.String()},
					},
				}},
				MongoResponses: []models.MongoResponse{{
					Message: &models.MongoOpMessage{
						Sections: []string{fmt.Sprintf(`{"ok":1,"n":1,"ack":"%s"}`, ansTok)},
					},
				}},
			},
		}
	}

	mocks := make([]*models.Mock, numDocs)
	var totalBytes int
	for i := 0; i < numDocs; i++ {
		mocks[i] = buildLargeMongoMock(i)
		totalBytes += len(mocks[i].Spec.MongoRequests[0].Message.(*models.MongoOpMessage).Sections[0])
	}

	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	p := &prebuiltOriginTestProxy{mm: mm}
	cfg := &config.Config{}
	cfg.Test.StrictMockWindow = true
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
	defer closeAgentDiskMocks(a)

	tIngest := time.Now()
	ingestViaStagedBatches(t, a, mocks, nil, 15)
	ingestDur := time.Since(tIngest)

	if err := a.UpdateMockParams(context.Background(), models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: time.Now(),
		Exact: &models.ExactServing{Stage: true},
	}); err != nil {
		t.Fatalf("UpdateMockParams: %v", err)
	}

	callsBefore := p.recordedAllCalls.Load()
	tFirst := time.Now()
	newKS, _, _ := integrations.DynamicValOriginIndex(mm)
	firstDur := time.Since(tFirst)
	newOpts := integrations.DynamicValOptions(mm, base.Add(2*time.Hour))
	deltaCalls := p.recordedAllCalls.Load() - callsBefore

	_, mmOld := buildOldScanSnapshot(t, a)
	oldKS, _, _ := integrations.DynamicValOriginIndex(mmOld)

	t.Logf("60x550KB (%.1f MiB): stagedIngest=%v firstUnknownCall=%v recordedAllCalls=%d frozenBytes=%.2fMiB",
		float64(totalBytes)/(1<<20), ingestDur, firstDur, deltaCalls, float64(newKS.FrozenBytes())/(1<<20))

	if deltaCalls != 0 {
		t.Fatalf("expected 0 RangeAll calls, got %d", deltaCalls)
	}
	if firstDur > 5*time.Millisecond {
		t.Fatalf("first unknown call took %v, want <= 5ms", firstDur)
	}
	if newOpts.IndexIncomplete || !newKS.EqualFrozen(oldKS) {
		t.Fatalf("60x550KB prebuilt index mismatch vs old scan (incomplete=%v)", newOpts.IndexIncomplete)
	}
	if !newOpts.IsKnownValue("large-ans-0000-cafebabe0000") || !newOpts.IsKnownValue("large-ans-0059-cafebabe0000") {
		t.Fatal("missing recorded answer tokens in 60x550KB index")
	}
	if newOpts.IsKnownValue("large-req-0000-000000000000") || !newOpts.IsKnownRecordedValue("large-req-0000-000000000000") {
		t.Fatal("request-only token origin mismatch in 60x550KB index")
	}
}
