package http

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	storeMocksBatchMaxMocks = 500
	storeMocksBatchMaxBytes = 8 << 20 // 8 MiB uncompressed target per batch
	// storeMocksHydrateSubBatchMaxBytes caps how many raw on-disk bytes of a
	// single 500-mock / 8 MiB wire batch are decoded into Go structs at once
	// when a BatchPayloadMutator is attached (when none is attached, mocks
	// stream 1-by-1). Wire HTTP batches and zstd frames stay identical.
	storeMocksHydrateSubBatchMaxBytes = 1 << 20
	// storeMocksBatchZstdWindow bounds the client zstd encoder sliding window
	// so its reusable history buffer is ~1 MiB instead of 16 MiB (8 MiB window)
	// while remaining well within the agent's models.MockStreamZstdWindow limit.
	storeMocksBatchZstdWindow = 512 << 10
	// storeMocksPrefetchMaxBatchBytes caps 1-batch-ahead pipelined preparation
	// to small batches (<= 2 MiB uncompressed). Batches over 2 MiB are never
	// prepared ahead while a prior batch is uploading and wait for their own
	// upload to finish before hydrating the next batch so CLI peak RSS stays
	// bounded on multi-MiB payloads.
	storeMocksPrefetchMaxBatchBytes = 2 << 20
	// storeMocksZstdReuseMaxBatchBytes caps reusable zstd encoder lifetime to
	// small/medium batches. Large batches (> 8 MiB, e.g. 16 MiB gRPC payloads)
	// use a per-batch encoder dropped on return so its 16 MiB history buffer is
	// never pinned in RAM alongside the next batch's payload hydration.
	storeMocksZstdReuseMaxBatchBytes = storeMocksBatchMaxBytes
	storeMocksBatchTimeout           = 120 * time.Second
	storeMocksAbortTimeout           = 5 * time.Second
	storeMocksMaxRetries             = 5
	storeMocksMaxRestarts            = 3
)

// storeMocksRetryBaseDelay is the base exponential backoff delay between
// transient batch retries (capped at storeMocksRetryMaxDelay). Variable so
// unit tests can run retry scenarios without sleeping seconds.
var (
	storeMocksRetryBaseDelay = 250 * time.Millisecond
	storeMocksRetryMaxDelay  = 4 * time.Second
)

type storeMocksCaps struct {
	encoding   string
	batched    bool
	instanceID string
}

// probeStoreMocksCaps queries GET /agent/health once to learn whether the
// agent supports zstd compression and the batched-v1 storemocks protocol, along
// with its process instance ID.
func (a *AgentClient) probeStoreMocksCaps(ctx context.Context) storeMocksCaps {
	pctx, cancel := context.WithTimeout(ctx, storeMocksEncodingProbeTimeout)
	defer cancel()
	req, err := newAgentRequest(pctx, http.MethodGet, fmt.Sprintf("%s/health", a.conf.AgentURI()), nil)
	if err != nil {
		return storeMocksCaps{}
	}
	res, err := doAgent(&a.client, req)
	if err != nil {
		a.logger.Debug("could not probe agent storemocks capabilities; falling back to legacy uncompressed stream", zap.Error(err))
		return storeMocksCaps{}
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode != http.StatusOK {
		return storeMocksCaps{}
	}
	var caps storeMocksCaps
	if acceptsEncoding(res.Header.Values("Accept-Encoding"), models.MockStreamEncodingZstd) {
		caps.encoding = models.MockStreamEncodingZstd
	}
	if strings.EqualFold(strings.TrimSpace(res.Header.Get(models.StoreMocksProtocolHeader)), models.StoreMocksProtocolBatchedV1) {
		caps.batched = true
	}
	caps.instanceID = res.Header.Get(models.AgentInstanceHeader)
	return caps
}

// estimateMockBytes returns an approximate uncompressed byte size for m so
// batches stay bounded to <= storeMocksBatchMaxBytes without reading payloads
// off disk ahead of time.
func estimateMockBytes(m *models.Mock) int {
	if m == nil {
		return 0
	}
	if n := m.PayloadDiskBytes(); n > 0 {
		return n
	}
	est := 512 + len(m.Name)
	if m.Spec.HTTPReq != nil {
		est += len(m.Spec.HTTPReq.URL) + len(m.Spec.HTTPReq.Body)
	}
	if m.Spec.HTTPResp != nil {
		est += len(m.Spec.HTTPResp.Body)
	}
	if m.Spec.GRPCReq != nil {
		est += len(m.Spec.GRPCReq.Body.DecodedData)
	}
	if m.Spec.GRPCResp != nil {
		est += len(m.Spec.GRPCResp.Body.DecodedData)
	}
	if m.Spec.HTTP2Req != nil {
		est += len(m.Spec.HTTP2Req.URL) + len(m.Spec.HTTP2Req.Body)
	}
	if m.Spec.HTTP2Resp != nil {
		est += len(m.Spec.HTTP2Resp.Body)
	}
	for i := range m.Spec.GenericRequests {
		for j := range m.Spec.GenericRequests[i].Message {
			est += len(m.Spec.GenericRequests[i].Message[j].Data)
		}
	}
	for i := range m.Spec.GenericResponses {
		for j := range m.Spec.GenericResponses[i].Message {
			est += len(m.Spec.GenericResponses[i].Message[j].Data)
		}
	}
	for i := range m.Spec.MongoRequests {
		est += estimateMongoMessageBytes(m.Spec.MongoRequests[i].Message)
	}
	for i := range m.Spec.MongoResponses {
		est += estimateMongoMessageBytes(m.Spec.MongoResponses[i].Message)
	}
	est += len(m.Spec.MySQLRequests) * 512
	for i := range m.Spec.MySQLResponses {
		est += 256 + len(m.Spec.MySQLResponses[i].Payload)
	}
	return est
}

func estimateMongoMessageBytes(msg any) int {
	est := 256
	switch v := msg.(type) {
	case *models.MongoOpMessage:
		if v != nil {
			for _, s := range v.Sections {
				est += len(s)
			}
		}
	case *models.MongoOpReply:
		if v != nil {
			for _, d := range v.Documents {
				est += len(d)
			}
		}
	case *models.MongoOpQuery:
		if v != nil {
			est += len(v.FullCollectionName) + len(v.Query) + len(v.ReturnFieldsSelector)
		}
	case *models.MongoOpInsert:
		if v != nil {
			est += len(v.FullCollectionName)
			for _, d := range v.Documents {
				est += len(d)
			}
		}
	case *models.MongoOpUpdate:
		if v != nil {
			est += len(v.FullCollectionName) + len(v.Selector) + len(v.Update)
		}
	case *models.MongoOpDelete:
		if v != nil {
			est += len(v.FullCollectionName) + len(v.Selector)
		}
	case *models.MongoOpCompressed:
		if v != nil {
			est += len(v.CompressedData)
			if int(v.UncompressedSize) > len(v.CompressedData) {
				est += int(v.UncompressedSize)
			}
		}
	}
	return est
}

// nextStoreMocksBatch returns the prefix of remaining to send in the next
// batch: at least 1 mock, at most storeMocksBatchMaxMocks mocks, and bounded
// by storeMocksBatchMaxBytes estimated uncompressed bytes.
func nextStoreMocksBatch(remaining []*models.Mock) []*models.Mock {
	if len(remaining) == 0 {
		return nil
	}
	limit := min(len(remaining), storeMocksBatchMaxMocks)
	totalBytes := 0
	n := 0
	for n < limit {
		sz := estimateMockBytes(remaining[n])
		if n > 0 && totalBytes+sz > storeMocksBatchMaxBytes {
			break
		}
		totalBytes += sz
		n++
	}
	return remaining[:n]
}

func estimateBatchBytes(chunk []*models.Mock) int {
	total := 0
	for _, m := range chunk {
		total += estimateMockBytes(m)
	}
	return total
}

// newStoreMocksBatchZstdWriter allocates one reusable zstd encoder for a
// batched /storemocks upload so consecutive batches reuse its bounded history
// buffer via Reset instead of allocating a fresh encoder per batch.
func newStoreMocksBatchZstdWriter() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithWindowSize(storeMocksBatchZstdWindow),
		zstd.WithEncoderConcurrency(1))
}

// encodeStoreMocksBatch encodes MockBatchHeader followed by mocks as a gob
// stream, optionally zstd-compressed. When zw is non-nil it is reset and
// reused across batches to avoid allocating a fresh zstd encoder per batch,
// while each batch gets its own fresh send buffer so an early HTTP reply,
// retry, or timeout can never race a later batch's encoding.
func encodeStoreMocksBatch(seq int, mocks []*models.Mock, encoding string, zw *zstd.Encoder) ([]byte, int64, error) {
	var wireBuf bytes.Buffer
	var rawBytes atomic.Int64
	var out io.Writer = &wireBuf
	var activeZW *zstd.Encoder
	if encoding == models.MockStreamEncodingZstd {
		if zw != nil {
			zw.Reset(&wireBuf)
			activeZW = zw
		} else {
			var err error
			activeZW, err = zstd.NewWriter(&wireBuf,
				zstd.WithEncoderLevel(zstd.SpeedFastest),
				zstd.WithWindowSize(storeMocksBatchZstdWindow),
				zstd.WithEncoderConcurrency(1))
			if err != nil {
				return nil, 0, fmt.Errorf("start zstd encoder for batch %d: %w", seq, err)
			}
		}
		out = activeZW
	}
	enc := gob.NewEncoder(countingWriter{w: out, n: &rawBytes})
	if err := enc.Encode(models.MockBatchHeader{Seq: seq, Count: len(mocks)}); err != nil {
		if activeZW != nil {
			_ = activeZW.Close()
			if zw != nil {
				zw.Reset(nil)
			}
		}
		return nil, 0, fmt.Errorf("encode batch %d header: %w", seq, err)
	}
	for i, m := range mocks {
		if err := enc.Encode(m); err != nil {
			if activeZW != nil {
				_ = activeZW.Close()
				if zw != nil {
					zw.Reset(nil)
				}
			}
			return nil, 0, fmt.Errorf("encode batch %d mock %d/%d: %w", seq, i+1, len(mocks), err)
		}
	}
	if activeZW != nil {
		err := activeZW.Close()
		if zw != nil {
			zw.Reset(nil)
		}
		if err != nil {
			return nil, 0, fmt.Errorf("finish zstd frame for batch %d: %w", seq, err)
		}
	}
	return wireBuf.Bytes(), rawBytes.Load(), nil
}

// encodeStoreMocksBatchStreaming encodes MockBatchHeader followed by chunk as a
// gob stream (optionally zstd-compressed), hydrating on-disk payloads through
// models.ForEachPayload so peak live decoded structs stay bounded (1 mock at a
// time without a BatchPayloadMutator, <= storeMocksHydrateSubBatchMaxBytes with
// one) inside the same batched-v1 HTTP request and zstd frame.
func encodeStoreMocksBatchStreaming(ctx context.Context, seq int, chunk []*models.Mock, encoding string, zw *zstd.Encoder) ([]byte, int64, int64, error) {
	var wireBuf bytes.Buffer
	var rawBytes atomic.Int64
	var out io.Writer = &wireBuf
	var activeZW *zstd.Encoder
	closeZW := func() {
		if activeZW != nil {
			_ = activeZW.Close()
			if zw != nil {
				zw.Reset(nil)
			}
		}
	}
	if encoding == models.MockStreamEncodingZstd {
		if zw != nil {
			zw.Reset(&wireBuf)
			activeZW = zw
		} else {
			var err error
			activeZW, err = zstd.NewWriter(&wireBuf,
				zstd.WithEncoderLevel(zstd.SpeedFastest),
				zstd.WithWindowSize(storeMocksBatchZstdWindow),
				zstd.WithEncoderConcurrency(1))
			if err != nil {
				return nil, 0, 0, fmt.Errorf("start zstd encoder for batch %d: %w", seq, err)
			}
		}
		out = activeZW
	}
	enc := gob.NewEncoder(countingWriter{w: out, n: &rawBytes})
	if err := enc.Encode(models.MockBatchHeader{Seq: seq, Count: len(chunk)}); err != nil {
		closeZW()
		return nil, 0, 0, fmt.Errorf("encode batch %d header: %w", seq, err)
	}
	rb, err := models.ForEachPayload(ctx, chunk, storeMocksHydrateSubBatchMaxBytes, func(i int, m *models.Mock) error {
		if err := enc.Encode(m); err != nil {
			return fmt.Errorf("encode batch %d mock %d/%d: %w", seq, i+1, len(chunk), err)
		}
		return nil
	})
	if err != nil {
		closeZW()
		return nil, 0, rb, err
	}
	if activeZW != nil {
		err := activeZW.Close()
		if zw != nil {
			zw.Reset(nil)
		}
		if err != nil {
			return nil, 0, rb, fmt.Errorf("finish zstd frame for batch %d: %w", seq, err)
		}
	}
	return wireBuf.Bytes(), rawBytes.Load(), rb, nil
}

// isTransientStoreMocksErr reports whether err is a transport drop/reset or
// per-request timeout worth retrying against the same staging session.
func isTransientStoreMocksErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection reset by peer",
		"broken pipe",
		"unexpected eof",
		"eof",
		"use of closed network connection",
		"connection refused",
		"i/o timeout",
		"client connection lost",
		"server sent goaway",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func sleepStoreMocksBackoff(ctx context.Context, attempt int) error {
	delay := storeMocksRetryBaseDelay
	for i := 0; i < attempt && delay < storeMocksRetryMaxDelay; i++ {
		delay *= 2
	}
	if delay > storeMocksRetryMaxDelay {
		delay = storeMocksRetryMaxDelay
	}
	if delay <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type preparedStoreMocksBatch struct {
	seq            int
	wireBytes      []byte
	rawBytes       int64
	readBack       int64
	largeBatch     bool
	noPrefetch     bool
	waitUploadDone bool
	err            error
}

// prepareStoreMocksBatch hydrates and encodes one bounded storemocks batch.
// When hasMore is true and the batch is small/medium (<= 8 MiB), it reuses
// *batchZW across consecutive batches; for large batches (> 8 MiB) it releases
// *batchZW before hydration so the encoder history buffer never overlaps with
// large payload hydration in RAM. Batches above storeMocksPrefetchMaxBatchBytes
// (2 MiB) are flagged noPrefetch so the pipeline serializes around them.
func prepareStoreMocksBatch(
	ctx context.Context,
	seq int,
	chunk []*models.Mock,
	hasMore bool,
	encoding string,
	batchZW **zstd.Encoder,
	releaseBatchZW func(),
) preparedStoreMocksBatch {
	estBytes := estimateBatchBytes(chunk)
	largeBatch := estBytes > storeMocksZstdReuseMaxBatchBytes
	noPrefetch := estBytes > storeMocksPrefetchMaxBatchBytes
	if largeBatch {
		releaseBatchZW()
	}

	var useZW *zstd.Encoder
	if encoding == models.MockStreamEncodingZstd && !largeBatch {
		if *batchZW == nil && hasMore {
			zw, zerr := newStoreMocksBatchZstdWriter()
			if zerr != nil {
				return preparedStoreMocksBatch{
					seq:        seq,
					largeBatch: largeBatch,
					noPrefetch: noPrefetch,
					err:        fmt.Errorf("start zstd encoder: %w", zerr),
				}
			}
			*batchZW = zw
		}
		useZW = *batchZW
	}

	wireBytes, rawBytes, rb, err := encodeStoreMocksBatchStreaming(ctx, seq, chunk, encoding, useZW)
	if err != nil {
		return preparedStoreMocksBatch{seq: seq, readBack: rb, largeBatch: largeBatch, noPrefetch: noPrefetch, err: err}
	}
	if rawBytes > storeMocksZstdReuseMaxBatchBytes {
		releaseBatchZW()
		largeBatch = true
	}
	if rawBytes > storeMocksPrefetchMaxBatchBytes {
		noPrefetch = true
	}
	return preparedStoreMocksBatch{
		seq:        seq,
		wireBytes:  wireBytes,
		rawBytes:   rawBytes,
		readBack:   rb,
		largeBatch: largeBatch,
		noPrefetch: noPrefetch,
	}
}

func (a *AgentClient) storeMocksBatched(ctx context.Context, filtered []*models.Mock, unFiltered []*models.Mock, caps storeMocksCaps) error {
	start := time.Now()
	all := make([]*models.Mock, 0, len(filtered)+len(unFiltered))
	all = append(all, filtered...)
	all = append(all, unFiltered...)

	hasMultipleBatches := len(all) > 0 && len(nextStoreMocksBatch(all)) < len(all)

	var lastRestartReason string
	for restart := 0; restart < storeMocksMaxRestarts; restart++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if restart > 0 {
			a.logger.Warn("restarting batched storemocks upload from begin",
				zap.Int("restartAttempt", restart),
				zap.String("reason", lastRestartReason))
			if err := sleepStoreMocksBackoff(ctx, restart-1); err != nil {
				return err
			}
			if err := a.runStoreMocksPrelude(ctx, filtered, unFiltered); err != nil {
				return err
			}
		}

		stagingID, instanceID, err := a.beginStoreMocks(ctx, len(filtered), len(unFiltered))
		if err != nil {
			return err
		}
		if instanceID == "" {
			instanceID = caps.instanceID
		}

		var totalRaw, totalWire, totalReadBack int64
		var batchesSent, retriesUsed int
		needRestart := false

		if !hasMultipleBatches {
			if len(all) > 0 {
				if err := ctx.Err(); err != nil {
					a.abortStoreMocksBestEffort(stagingID)
					return err
				}
				var singleZW *zstd.Encoder
				releaseSingleZW := func() {
					if singleZW != nil {
						_ = singleZW.Close()
						singleZW.Reset(nil)
						singleZW = nil
					}
				}
				item := prepareStoreMocksBatch(ctx, 0, all, false, caps.encoding, &singleZW, releaseSingleZW)
				releaseSingleZW()
				totalReadBack += item.readBack
				if item.err != nil {
					a.abortStoreMocksBestEffort(stagingID)
					return fmt.Errorf("failed to send the mocks to the agent: %w", item.err)
				}
				wireLen := int64(len(item.wireBytes))
				restartReason, retries, err := a.sendStoreMocksBatch(ctx, stagingID, item.seq, item.wireBytes, caps.encoding, instanceID)
				item.wireBytes = nil
				retriesUsed += retries
				if restartReason != "" {
					lastRestartReason = restartReason
					needRestart = true
				} else if err != nil {
					a.abortStoreMocksBestEffort(stagingID)
					return err
				} else {
					totalRaw += item.rawBytes
					totalWire += wireLen
					batchesSent++
				}
			}
		} else {
			// Pipeline batch preparation 1 batch ahead of HTTP upload so
			// runner YAML hydration + gob/zstd encoding overlaps with agent
			// ingest. An unbuffered channel caps in-flight prefetch to at most
			// 1 compressed batch, and prefetch is limited to batches <= 2 MiB:
			// any batch > 2 MiB waits for the prior upload to finish before
			// hydrating and waits for its own upload to finish before hydrating
			// the next batch so CLI peak RSS stays bounded.
			prepCtx, cancelPrep := context.WithCancel(ctx)
			ready := make(chan preparedStoreMocksBatch)
			uploadDone := make(chan struct{}, 1)
			var prepWG sync.WaitGroup
			prepWG.Add(1)
			go func() {
				defer prepWG.Done()
				defer close(ready)
				var batchZW *zstd.Encoder
				releaseBatchZW := func() {
					if batchZW != nil {
						_ = batchZW.Close()
						batchZW.Reset(nil)
						batchZW = nil
					}
				}
				defer releaseBatchZW()

				for pos, seq := 0, 0; pos < len(all); seq++ {
					if err := prepCtx.Err(); err != nil {
						return
					}
					chunk := nextStoreMocksBatch(all[pos:])
					hasMore := pos+len(chunk) < len(all)
					item := prepareStoreMocksBatch(prepCtx, seq, chunk, hasMore, caps.encoding, &batchZW, releaseBatchZW)
					nextOverPrefetch := hasMore && estimateBatchBytes(nextStoreMocksBatch(all[pos+len(chunk):])) > storeMocksPrefetchMaxBatchBytes
					item.waitUploadDone = hasMore && (item.noPrefetch || nextOverPrefetch)
					select {
					case ready <- item:
					case <-prepCtx.Done():
						return
					}
					if item.err != nil {
						return
					}
					if item.waitUploadDone {
						select {
						case <-uploadDone:
						case <-prepCtx.Done():
							return
						}
					}
					pos += len(chunk)
				}
			}()
			stopPrep := func() {
				cancelPrep()
				prepWG.Wait()
			}

			for item := range ready {
				totalReadBack += item.readBack
				if item.err != nil {
					stopPrep()
					a.abortStoreMocksBestEffort(stagingID)
					if ctxErr := ctx.Err(); ctxErr != nil {
						return ctxErr
					}
					return fmt.Errorf("failed to send the mocks to the agent: %w", item.err)
				}
				if err := ctx.Err(); err != nil {
					stopPrep()
					a.abortStoreMocksBestEffort(stagingID)
					return err
				}
				wireLen := int64(len(item.wireBytes))
				restartReason, retries, err := a.sendStoreMocksBatch(ctx, stagingID, item.seq, item.wireBytes, caps.encoding, instanceID)
				item.wireBytes = nil
				retriesUsed += retries
				if restartReason != "" {
					lastRestartReason = restartReason
					needRestart = true
					stopPrep()
					break
				}
				if err != nil {
					stopPrep()
					a.abortStoreMocksBestEffort(stagingID)
					return err
				}
				if item.waitUploadDone {
					select {
					case uploadDone <- struct{}{}:
					case <-prepCtx.Done():
					}
				}
				totalRaw += item.rawBytes
				totalWire += wireLen
				batchesSent++
			}
			stopPrep()
			if !needRestart && ctx.Err() != nil {
				a.abortStoreMocksBestEffort(stagingID)
				return ctx.Err()
			}
		}

		if needRestart {
			continue
		}

		concurrent, restartReason, retries, err := a.commitStoreMocks(ctx, stagingID, instanceID)
		retriesUsed += retries
		if restartReason != "" {
			lastRestartReason = restartReason
			continue
		}
		if err != nil {
			a.abortStoreMocksBestEffort(stagingID)
			return err
		}

		a.concurrentServing.Store(concurrent)
		a.logger.Info("stored the mocks on the agent",
			zap.String("protocol", models.StoreMocksProtocolBatchedV1),
			zap.Int("mocks", len(all)),
			zap.Int("batches", batchesSent),
			zap.Int("retries", retriesUsed),
			zap.Int("restarts", restart),
			zap.Int64("payloadsReadBack", totalReadBack),
			zap.Int64("bytes", totalRaw),
			zap.Int64("sentBytes", totalWire),
			zap.String("encoding", encodingName(caps.encoding)),
			zap.Duration("took", time.Since(start)))
		return nil
	}

	return fmt.Errorf("storemocks failed after %d staging restarts: %s", storeMocksMaxRestarts, lastRestartReason)
}

func (a *AgentClient) beginStoreMocks(ctx context.Context, filteredCount, unfilteredCount int) (string, string, error) {
	bodyBytes, err := json.Marshal(models.StoreMocksBeginReq{
		FilteredCount:   filteredCount,
		UnfilteredCount: unfilteredCount,
	})
	if err != nil {
		return "", "", fmt.Errorf("marshal storemocks begin request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/storemocks/begin", a.conf.AgentURI())

	for attempt := 0; attempt <= storeMocksMaxRetries; attempt++ {
		if attempt > 0 {
			if err := sleepStoreMocksBackoff(ctx, attempt-1); err != nil {
				return "", "", err
			}
		}
		reqCtx, cancel := context.WithTimeout(ctx, storeMocksBatchTimeout)
		req, err := newAgentRequest(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			cancel()
			return "", "", fmt.Errorf("create request for storemocks begin: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := doAgent(&a.client, req)
		if err != nil {
			cancel()
			if isTransientStoreMocksErr(ctx, err) && attempt < storeMocksMaxRetries {
				a.logger.Warn("retrying storemocks begin after transport error",
					zap.Int("attempt", attempt+1), zap.Error(err))
				continue
			}
			return "", "", fmt.Errorf("send request for storemocks begin: %w", err)
		}

		respBody, readErr := io.ReadAll(io.LimitReader(res.Body, maxStoreMocksFailBody+1))
		_ = res.Body.Close()
		cancel()
		if readErr != nil {
			if isTransientStoreMocksErr(ctx, readErr) && attempt < storeMocksMaxRetries {
				continue
			}
			return "", "", fmt.Errorf("read storemocks begin response: %w", readErr)
		}

		var resp models.StoreMocksBeginResp
		if decErr := json.Unmarshal(respBody, &resp); decErr != nil {
			return "", "", fmt.Errorf("storemocks begin http %d: decode response: %w", res.StatusCode, decErr)
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 || !resp.IsSuccess {
			if resp.ErrorMsg != "" {
				return "", "", fmt.Errorf("storemocks begin failed (status %d): %s", res.StatusCode, resp.ErrorMsg)
			}
			return "", "", fmt.Errorf("storemocks begin failed (status %d)", res.StatusCode)
		}
		if resp.StagingID == "" {
			return "", "", errors.New("storemocks begin succeeded without returning a stagingId")
		}
		return resp.StagingID, res.Header.Get(models.AgentInstanceHeader), nil
	}
	return "", "", errors.New("storemocks begin exhausted retries")
}

func (a *AgentClient) sendStoreMocksBatch(ctx context.Context, stagingID string, seq int, wireBytes []byte, encoding string, expectedInstance string) (restartReason string, retries int, err error) {
	endpoint := fmt.Sprintf("%s/storemocks/batch?id=%s&seq=%d",
		a.conf.AgentURI(), url.QueryEscape(stagingID), seq)

	for attempt := 0; attempt <= storeMocksMaxRetries; attempt++ {
		if attempt > 0 {
			retries++
			if err := sleepStoreMocksBackoff(ctx, attempt-1); err != nil {
				return "", retries, err
			}
		}

		reqCtx, cancel := context.WithTimeout(ctx, storeMocksBatchTimeout)
		req, err := newAgentRequest(reqCtx, http.MethodPost, endpoint, bytes.NewReader(wireBytes))
		if err != nil {
			cancel()
			return "", retries, fmt.Errorf("create request for storemocks batch %d: %w", seq, err)
		}
		req.ContentLength = int64(len(wireBytes))
		req.Header.Set("Content-Type", models.StoreMocksStreamContentType)
		req.Header.Set("Accept", "application/json")
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}

		res, err := doAgent(&a.client, req)
		if err != nil {
			cancel()
			if isTransientStoreMocksErr(ctx, err) && attempt < storeMocksMaxRetries {
				a.logger.Warn("retrying storemocks batch after transport error",
					zap.Int("seq", seq), zap.Int("attempt", attempt+1), zap.Error(err))
				continue
			}
			return "", retries, fmt.Errorf("send request for storemocks batch %d: %w", seq, err)
		}

		respInstance := res.Header.Get(models.AgentInstanceHeader)
		respBody, readErr := io.ReadAll(io.LimitReader(res.Body, maxStoreMocksFailBody+1))
		_ = res.Body.Close()
		cancel()

		if readErr != nil {
			if isTransientStoreMocksErr(ctx, readErr) && attempt < storeMocksMaxRetries {
				a.logger.Warn("retrying storemocks batch after response read error",
					zap.Int("seq", seq), zap.Int("attempt", attempt+1), zap.Error(readErr))
				continue
			}
			return "", retries, fmt.Errorf("read storemocks batch %d response: %w", seq, readErr)
		}

		if expectedInstance != "" && respInstance != "" && respInstance != expectedInstance {
			return fmt.Sprintf("agent instance changed from %q to %q during batch %d", expectedInstance, respInstance, seq), retries, nil
		}
		if res.StatusCode == http.StatusNotFound {
			return fmt.Sprintf("staging session %q lost (404) at batch %d", stagingID, seq), retries, nil
		}
		if res.StatusCode == http.StatusUnprocessableEntity {
			if refusal, ok := decodeMockRefusal(respBody); ok {
				return "", retries, refusal
			}
		}

		var resp models.StoreMocksBatchResp
		decErr := json.Unmarshal(respBody, &resp)
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			if decErr != nil {
				return "", retries, fmt.Errorf("decode storemocks batch %d response: %w", seq, decErr)
			}
			if !resp.IsSuccess {
				if resp.ErrorMsg != "" {
					return "", retries, fmt.Errorf("storemocks batch %d failed: %s", seq, resp.ErrorMsg)
				}
				return "", retries, fmt.Errorf("storemocks batch %d failed with status %d and no message", seq, res.StatusCode)
			}
			return "", retries, nil
		}

		if decErr == nil && resp.ErrorMsg != "" {
			return "", retries, fmt.Errorf("storemocks batch %d failed (status %d): %s", seq, res.StatusCode, resp.ErrorMsg)
		}
		return "", retries, fmt.Errorf("storemocks batch %d failed (status %d): %s", seq, res.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return "", retries, fmt.Errorf("storemocks batch %d exhausted retries", seq)
}

func (a *AgentClient) commitStoreMocks(ctx context.Context, stagingID string, expectedInstance string) (concurrent bool, restartReason string, retries int, err error) {
	endpoint := fmt.Sprintf("%s/storemocks/commit?id=%s", a.conf.AgentURI(), url.QueryEscape(stagingID))

	for attempt := 0; attempt <= storeMocksMaxRetries; attempt++ {
		if attempt > 0 {
			retries++
			if err := sleepStoreMocksBackoff(ctx, attempt-1); err != nil {
				return false, "", retries, err
			}
		}

		reqCtx, cancel := context.WithTimeout(ctx, storeMocksBatchTimeout)
		req, err := newAgentRequest(reqCtx, http.MethodPost, endpoint, nil)
		if err != nil {
			cancel()
			return false, "", retries, fmt.Errorf("create request for storemocks commit: %w", err)
		}
		req.Header.Set("Accept", "application/json")

		res, err := doAgent(&a.client, req)
		if err != nil {
			cancel()
			if isTransientStoreMocksErr(ctx, err) && attempt < storeMocksMaxRetries {
				a.logger.Warn("retrying storemocks commit after transport error",
					zap.Int("attempt", attempt+1), zap.Error(err))
				continue
			}
			return false, "", retries, fmt.Errorf("send request for storemocks commit: %w", err)
		}

		respInstance := res.Header.Get(models.AgentInstanceHeader)
		exactConcurrent := res.Header.Get(models.ExactConcurrentHeader) == models.ExactConcurrentServes
		exactServingAck := models.IsExactServingAck(res.Header.Get(models.ExactServingAckHeader))
		respBody, readErr := io.ReadAll(io.LimitReader(res.Body, maxStoreMocksFailBody+1))
		_ = res.Body.Close()
		cancel()

		if readErr != nil {
			if isTransientStoreMocksErr(ctx, readErr) && attempt < storeMocksMaxRetries {
				continue
			}
			return false, "", retries, fmt.Errorf("read storemocks commit response: %w", readErr)
		}

		if expectedInstance != "" && respInstance != "" && respInstance != expectedInstance {
			return false, fmt.Sprintf("agent instance changed from %q to %q during commit", expectedInstance, respInstance), retries, nil
		}
		if res.StatusCode == http.StatusNotFound {
			return false, fmt.Sprintf("staging session %q lost (404) at commit", stagingID), retries, nil
		}

		var resp models.AgentResp
		decErr := json.Unmarshal(respBody, &resp)
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			if decErr != nil {
				return false, "", retries, fmt.Errorf("decode storemocks commit response: %w", decErr)
			}
			if !resp.IsSuccess {
				if resp.ErrorMsg != "" {
					return false, "", retries, fmt.Errorf("storemocks commit failed: %s", resp.ErrorMsg)
				}
				return false, "", retries, fmt.Errorf("storemocks commit failed with status %d and no message", res.StatusCode)
			}
			a.storeMocksExactAck.Store(exactServingAck)
			return exactConcurrent, "", retries, nil
		}

		if decErr == nil && resp.ErrorMsg != "" {
			return false, "", retries, fmt.Errorf("storemocks commit failed (status %d): %s", res.StatusCode, resp.ErrorMsg)
		}
		return false, "", retries, fmt.Errorf("storemocks commit failed (status %d): %s", res.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return false, "", retries, errors.New("storemocks commit exhausted retries")
}

func (a *AgentClient) abortStoreMocksBestEffort(stagingID string) {
	if stagingID == "" {
		return
	}
	abortCtx, cancel := context.WithTimeout(context.Background(), storeMocksAbortTimeout)
	defer cancel()
	endpoint := fmt.Sprintf("%s/storemocks/abort?id=%s", a.conf.AgentURI(), url.QueryEscape(stagingID))
	req, err := newAgentRequest(abortCtx, http.MethodPost, endpoint, nil)
	if err != nil {
		return
	}
	res, err := doAgent(&a.client, req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	_ = res.Body.Close()
}
