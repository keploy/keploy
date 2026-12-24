package proxy

import (
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestDiskMocks_SpillResponseInPlace_HTTPMongoAndConcurrency(t *testing.T) {
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	ts := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	t.Run("spills large HTTP response in place and preserves digest, stored size, idempotency, and concurrent reuse", func(t *testing.T) {
		body := strings.Repeat(`{"key":"value","n":12345}`, 2048) // ~50 KiB >= responseSpillMinBytes
		m := &models.Mock{
			Name: "http-session-big",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/api"},
				HTTPResp:         &models.HTTPResp{StatusCode: 201, Header: map[string]string{"X-Test": "1"}, Body: body},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.DeriveLifetime()
		require.Equal(t, models.LifetimeSession, m.TestModeInfo.Lifetime)
		wantBytes, wantDigest := models.ResponsePayloadDigest(m)

		spilled, err := d.SpillResponseInPlace(m)
		require.NoError(t, err)
		require.True(t, spilled)
		require.Nil(t, m.Spec.HTTPResp, "resident HTTPResp must be cleared after in-place spill")
		require.True(t, m.HasSpilledResponse())
		require.Greater(t, m.StoredSize(), int64(0), "StoredSize must record spilled response bytes")
		require.Equal(t, 1, d.SpilledResponses())

		// Double-spill is an idempotent no-op.
		spilledAgain, err := d.SpillResponseInPlace(m)
		require.NoError(t, err)
		require.False(t, spilledAgain)
		require.Equal(t, 1, d.SpilledResponses())

		gotBytes, ok := models.RecordedResponseBytes(m)
		require.True(t, ok, "SpillResponseInPlace must preserve O(1) RecordedResponseBytes")
		require.Equal(t, wantBytes, gotBytes)
		_, _, hasDigest := m.ResponseDigest()
		require.False(t, hasDigest, "SpillResponseInPlace must skip eager SHA-256 digest computation")

		require.NoError(t, d.Flush())
		d.Finalize()

		// Repeated concurrent ShallowCopy + DeepCopy hydration of the same
		// LifetimeSession mock must succeed across goroutines without racing
		// or mutating the parked original mock.
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for iter := 0; iter < 8; iter++ {
					var c *models.Mock
					if (id+iter)%2 == 0 {
						c = m.ShallowCopy()
					} else {
						c = m.DeepCopy()
					}
					require.NoError(t, c.HydrateResponse())
					require.NotNil(t, c.Spec.HTTPResp)
					require.Equal(t, 201, c.Spec.HTTPResp.StatusCode)
					require.Equal(t, "1", c.Spec.HTTPResp.Header["X-Test"])
					require.Equal(t, body, c.Spec.HTTPResp.Body)
					require.False(t, c.HasSpilledResponse())
					hBytes, hDigest := models.ResponsePayloadDigest(c)
					require.Equal(t, wantBytes, hBytes)
					require.Equal(t, wantDigest, hDigest)
				}
			}(i)
		}
		wg.Wait()
		require.Nil(t, m.Spec.HTTPResp, "original mock must remain parked after repeated copy hydrations")
		require.True(t, m.HasSpilledResponse())
	})

	t.Run("skips small HTTP, read-through, and unsupported protocols", func(t *testing.T) {
		small := &models.Mock{
			Name: "http-small",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "tiny"},
			},
		}
		spilled, err := d.SpillResponseInPlace(small)
		require.NoError(t, err)
		require.False(t, spilled)
		require.NotNil(t, small.Spec.HTTPResp)

		rt := &models.Mock{
			Name: "http-readthrough",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/rt/item/1"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("r", 64*1024)},
			},
		}
		models.MarkReadThrough(rt)
		rt.DeriveLifetime()
		require.True(t, rt.IsReadThrough(), "fixture must satisfy IsReadThrough")
		spilled, err = d.SpillResponseInPlace(rt)
		require.NoError(t, err)
		require.False(t, spilled)
		require.NotNil(t, rt.Spec.HTTPResp)

		h2 := &models.Mock{
			Name: "http2-big",
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: strings.Repeat("2", 64*1024)},
			},
		}
		spilled, err = d.SpillResponseInPlace(h2)
		require.NoError(t, err)
		require.False(t, spilled)
		require.NotNil(t, h2.Spec.HTTP2Resp)
	})

	t.Run("spills large Mongo response in place and keeps small Mongo inline", func(t *testing.T) {
		bigSection := strings.Repeat("m", 64*1024)
		bigMongo := &models.Mock{
			Name: "mongo-session-big",
			Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoResponses: []models.MongoResponse{
					{
						Header: &models.MongoHeader{Opcode: 2013},
						Message: &models.MongoOpMessage{
							FlagBits: 0,
							Sections: []string{bigSection},
						},
					},
				},
			},
		}
		spilled, err := d.SpillResponseInPlace(bigMongo)
		require.NoError(t, err)
		require.True(t, spilled)
		require.Nil(t, bigMongo.Spec.MongoResponses)
		require.True(t, bigMongo.HasSpilledResponse())

		require.NoError(t, d.Flush())
		c := bigMongo.ShallowCopy()
		require.NoError(t, c.HydrateResponse())
		require.Len(t, c.Spec.MongoResponses, 1)
		msg, ok := c.Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
		require.True(t, ok)
		require.Equal(t, []string{bigSection}, msg.Sections)
		require.Nil(t, bigMongo.Spec.MongoResponses)

		smallMongo := &models.Mock{
			Name: "mongo-small",
			Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoResponses: []models.MongoResponse{
					{
						Header:  &models.MongoHeader{Opcode: 2013},
						Message: &models.MongoOpMessage{Sections: []string{"tiny"}},
					},
				},
			},
		}
		spilled, err = d.SpillResponseInPlace(smallMongo)
		require.NoError(t, err)
		require.False(t, spilled)
		require.Len(t, smallMongo.Spec.MongoResponses, 1)
	})

	t.Run("preserves IsMessageDelivery classification after response spill", func(t *testing.T) {
		sqsBody := `{"Messages":[{"MessageId":"msg-1","Body":"` + strings.Repeat("Q", 64*1024) + `"}]}`
		sqsMock := &models.Mock{
			Name: "sqs-receive-big",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":     "HTTP_CLIENT",
					"lifetime": models.MetadataLifetimePerTest,
				},
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "/000000000000/queue/",
					Header: map[string]string{
						"Content-Type": "application/x-amz-json-1.0",
						"X-Amz-Target": "AmazonSQS.ReceiveMessage",
					},
					Body: `{"MaxNumberOfMessages":10}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/x-amz-json-1.0"},
					Body:       sqsBody,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
		}
		require.True(t, models.IsMessageDelivery(sqsMock), "SQS ReceiveMessage fixture must be classified as message delivery before spill")

		spilled, err := d.SpillResponseInPlace(sqsMock)
		require.NoError(t, err)
		require.True(t, spilled)
		require.Nil(t, sqsMock.Spec.HTTPResp, "HTTPResp must be cleared after in-place spill")
		require.True(t, sqsMock.HasSpilledResponse())
		require.True(t, models.IsMessageDelivery(sqsMock), "IsMessageDelivery must remain true after response body is spilled")
		require.True(t, models.IsMessageDelivery(sqsMock.ShallowCopy()), "IsMessageDelivery must survive ShallowCopy while spilled")
	})

	t.Run("closed store returns error without mutating mock", func(t *testing.T) {
		d2, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		require.NoError(t, err)
		require.NoError(t, d2.Close())

		m := &models.Mock{
			Name: "http-closed",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("c", 64*1024)},
			},
		}
		spilled, err := d2.SpillResponseInPlace(m)
		require.Error(t, err)
		require.False(t, spilled)
		require.NotNil(t, m.Spec.HTTPResp)
	})
}

// TestSpillResponseInPlace_PropertySpillHydrateEqualsOriginal verifies the
// round-trip property spill -> hydrate == original across HTTP and Mongo
// sizes (below, at, and above the 8 KiB spill threshold), binary/NUL bytes,
// headers/metadata, repeated hydrations, and shallow copies.
func TestSpillResponseInPlace_PropertySpillHydrateEqualsOriginal(t *testing.T) {
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	ts := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	sizes := []int{0, 1, 8*1024 - 1, 8 * 1024, 8*1024 + 1, 64 * 1024, 192 * 1024}
	for _, sz := range sizes {
		raw := make([]byte, sz)
		for i := range raw {
			raw[i] = byte((i*31 + 7) % 256) // includes NUL & arbitrary non-UTF8 bytes
		}
		origBody := string(raw)
		origHeaders := map[string]string{
			"Content-Type": "application/octet-stream",
			"X-Size":       strings.Repeat("h", 32),
		}
		m := &models.Mock{
			Name: "prop-http-" + time.Duration(sz).String(),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP_CLIENT"},
				HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "/prop"},
				HTTPResp: &models.HTTPResp{
					StatusCode:    201,
					StatusMessage: "Created",
					Header:        origHeaders,
					Body:          origBody,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		origSize, origDigest := models.ResponsePayloadDigest(m)
		spilled, err := d.SpillResponseInPlace(m)
		require.NoError(t, err)
		if sz < responseSpillMinBytes {
			require.False(t, spilled, "size=%d below threshold must not spill", sz)
			require.NotNil(t, m.Spec.HTTPResp)
			require.Equal(t, origBody, m.Spec.HTTPResp.Body)
			continue
		}
		require.True(t, spilled, "size=%d >= threshold must spill", sz)
		require.Nil(t, m.Spec.HTTPResp)
		gotBytes, known := models.RecordedResponseBytes(m)
		require.True(t, known)
		require.Equal(t, origSize, gotBytes)
		_, _, hasDigest := m.ResponseDigest()
		require.False(t, hasDigest)

		// Hydrate twice on independent ShallowCopies: both must equal original byte-for-byte.
		for pass := 0; pass < 2; pass++ {
			cp := m.ShallowCopy()
			require.NoError(t, cp.HydrateResponse())
			require.NotNil(t, cp.Spec.HTTPResp)
			require.Equal(t, 201, cp.Spec.HTTPResp.StatusCode)
			require.Equal(t, "Created", cp.Spec.HTTPResp.StatusMessage)
			require.Equal(t, origHeaders, cp.Spec.HTTPResp.Header)
			require.Equal(t, origBody, cp.Spec.HTTPResp.Body)
			gotSize, gotDigest := models.ResponsePayloadDigest(cp)
			require.Equal(t, origSize, gotSize)
			require.Equal(t, origDigest, gotDigest)
		}
	}

	// Mongo property round-trip across OpMessage and OpReply with >8 KiB docs.
	for _, tc := range []struct {
		name string
		resp models.MongoResponse
	}{
		{
			name: "OpMessage-32KiB",
			resp: models.MongoResponse{
				Header:  &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{Sections: []string{strings.Repeat("M", 32*1024)}},
			},
		},
		{
			name: "OpReply-48KiB",
			resp: models.MongoResponse{
				Header:  &models.MongoHeader{Opcode: 1},
				Message: &models.MongoOpReply{Documents: []string{strings.Repeat("R", 24*1024), strings.Repeat("S", 24*1024)}},
			},
		},
	} {
		m := &models.Mock{
			Name: "prop-mongo-" + tc.name,
			Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoResponses: []models.MongoResponse{tc.resp},
			},
		}
		origSize, origDigest := models.ResponsePayloadDigest(m)
		spilled, err := d.SpillResponseInPlace(m)
		require.NoError(t, err)
		require.True(t, spilled)
		require.Nil(t, m.Spec.MongoResponses)
		_, known := models.RecordedResponseBytes(m)
		require.False(t, known, "Mongo in-place spill without eager digest reports unknown bytes")

		cp := m.ShallowCopy()
		require.NoError(t, cp.HydrateResponse())
		require.Equal(t, []models.MongoResponse{tc.resp}, cp.Spec.MongoResponses)
		gotSize, gotDigest := models.ResponsePayloadDigest(cp)
		require.Equal(t, origSize, gotSize)
		require.Equal(t, origDigest, gotDigest)
	}
}

func TestSpillResponseInPlace_BinaryBodyRawAndStreamBodyRoundTrip(t *testing.T) {
	d, err := NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	// Non-UTF-8 binary HTTP response stored in BodyRaw (BodyUndecoded=true, Body="").
	rawBytes := make([]byte, 24*1024)
	for i := range rawBytes {
		rawBytes[i] = byte((i*31 + 0x80) & 0xff)
	}
	rawBytes[0], rawBytes[1], rawBytes[2], rawBytes[3] = 0x00, 0xff, 0xfe, 0x80
	binMock := &models.Mock{
		Name: "http-binary-bodyraw",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "POST", URL: "/proto"},
			HTTPResp: &models.HTTPResp{
				StatusCode:    200,
				BodyUndecoded: true,
				BodyRaw:       append(models.BinaryBytes(nil), rawBytes...),
				Header:        map[string]string{"Content-Encoding": "zstd"},
			},
		},
	}
	require.True(t, EligibleForInPlaceResponseSpill(binMock))
	origBytes, ok := models.RecordedResponseBytes(binMock)
	require.True(t, ok)
	require.Equal(t, int64(len(rawBytes)), origBytes)
	origSize, origDigest := models.ResponsePayloadDigest(binMock)
	require.Equal(t, int64(len(rawBytes)), origSize)

	spilled, err := d.SpillResponseInPlace(binMock)
	require.NoError(t, err)
	require.True(t, spilled)
	require.Nil(t, binMock.Spec.HTTPResp)

	gotBytes, known := models.RecordedResponseBytes(binMock)
	require.True(t, known)
	require.Equal(t, origBytes, gotBytes)

	cp := binMock.ShallowCopy()
	require.NoError(t, cp.HydrateResponse())
	require.NotNil(t, cp.Spec.HTTPResp)
	require.True(t, cp.Spec.HTTPResp.BodyUndecoded)
	require.Equal(t, models.BinaryBytes(rawBytes), cp.Spec.HTTPResp.BodyRaw)
	gotSize, gotDigest := models.ResponsePayloadDigest(cp)
	require.Equal(t, origSize, gotSize)
	require.Equal(t, origDigest, gotDigest)

	// StreamBody HTTP response (Body="", StreamBody >= 8 KiB) also spills & round-trips.
	streamVal := strings.Repeat("S", 12*1024)
	streamMock := &models.Mock{
		Name: "http-stream-body",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "/events"},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				StreamBody: []models.HTTPStreamChunk{{
					Data: []models.HTTPStreamDataField{{Key: "data", Value: streamVal}},
				}},
			},
		},
	}
	require.True(t, EligibleForInPlaceResponseSpill(streamMock))
	spilled, err = d.SpillResponseInPlace(streamMock)
	require.NoError(t, err)
	require.True(t, spilled)
	require.Nil(t, streamMock.Spec.HTTPResp)
	cpStream := streamMock.ShallowCopy()
	require.NoError(t, cpStream.HydrateResponse())
	require.Len(t, cpStream.Spec.HTTPResp.StreamBody, 1)
	require.Equal(t, streamVal, cpStream.Spec.HTTPResp.StreamBody[0].Data[0].Value)

	// Legacy Expect: 100-continue refusal mock (without MetadataExpectContinueRefused)
	// must stay resident so isExpectContinueRefused can inspect StatusCode.
	legacyExpect := &models.Mock{
		Name: "http-legacy-expect-100-refusal",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: "POST",
				URL:    "/upload",
				Header: map[string]string{"Expect": "100-continue", "Content-Length": "1024"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 413,
				Body:       strings.Repeat("E", 16*1024),
			},
		},
	}
	require.False(t, EligibleForInPlaceResponseSpill(legacyExpect))
}

func TestDiskMocks_SpillLargeResponse_StreamsDirectlyWithoutRetainingEncBuf(t *testing.T) {
	// Small 1 MiB in-memory cache ensures >= 4 MiB responses stream directly to d.f.
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	// 1. 6 MiB HTTP text Body (with non-ASCII/NUL bytes and headers) via SpillResponseInPlace.
	raw := make([]byte, 6<<20)
	for i := range raw {
		raw[i] = byte((i*17 + 3) % 256)
	}
	bigBody := string(raw)
	httpMock := &models.Mock{
		Name: "http-large-6mib",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://svc/huge"},
			HTTPResp: &models.HTTPResp{
				StatusCode:    200,
				StatusMessage: "OK",
				Header:        map[string]string{"Content-Type": "application/octet-stream", "X-Large": "true"},
				Body:          bigBody,
			},
		},
	}

	spilled, err := d.SpillResponseInPlace(httpMock)
	require.NoError(t, err)
	require.True(t, spilled)
	require.Nil(t, httpMock.Spec.HTTPResp)
	require.True(t, httpMock.HasSpilledResponse())
	require.GreaterOrEqual(t, httpMock.StoredSize(), int64(len(bigBody)))
	gotBytes, ok := models.RecordedResponseBytes(httpMock)
	require.True(t, ok)
	require.Equal(t, int64(len(bigBody)), gotBytes)

	d.mu.Lock()
	encCap := d.records.encBuf.Cap()
	d.mu.Unlock()
	require.LessOrEqual(t, encCap, maxRetainedEncBufCap,
		"gobRecords.encBuf must never retain >2 MiB capacity after spilling a 6 MiB HTTP response (got %d)", encCap)

	// 2. 5 MiB binary BodyRaw via SpillResponseDeferred.
	rawBin := make([]byte, 5<<20)
	for i := range rawBin {
		rawBin[i] = byte((i*29 + 11) % 256)
	}
	binMock := &models.Mock{
		Name: "http-large-raw-5mib",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://svc/huge-raw"},
			HTTPResp: &models.HTTPResp{
				StatusCode:    206,
				BodyUndecoded: true,
				BodyRaw:       append(models.BinaryBytes(nil), rawBin...),
				Header:        map[string]string{"Content-Encoding": "gzip"},
			},
		},
	}
	queued, committed, err := d.SpillResponseDeferred(binMock)
	require.NoError(t, err)
	require.False(t, queued, "large >= 4 MiB response should stream immediately without queueing")
	require.Equal(t, []*models.Mock{binMock}, committed)
	require.Nil(t, binMock.Spec.HTTPResp)

	d.mu.Lock()
	encCap = d.records.encBuf.Cap()
	d.mu.Unlock()
	require.LessOrEqual(t, encCap, maxRetainedEncBufCap,
		"gobRecords.encBuf cap must stay <= 2 MiB after 5 MiB BodyRaw spill (got %d)", encCap)

	// 3. 5 MiB Mongo response via SpillResponseDeferred (standalone streaming fallback).
	bigMongoSec := strings.Repeat("M", 5<<20)
	mongoMock := &models.Mock{
		Name: "mongo-large-5mib",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoResponses: []models.MongoResponse{
				{
					Header:  &models.MongoHeader{Opcode: 2013},
					Message: &models.MongoOpMessage{Sections: []string{bigMongoSec}},
				},
			},
		},
	}
	queued, committed, err = d.SpillResponseDeferred(mongoMock)
	require.NoError(t, err)
	require.False(t, queued)
	require.Equal(t, []*models.Mock{mongoMock}, committed)
	require.Nil(t, mongoMock.Spec.MongoResponses)

	d.mu.Lock()
	encCap = d.records.encBuf.Cap()
	d.mu.Unlock()
	require.LessOrEqual(t, encCap, maxRetainedEncBufCap,
		"gobRecords.encBuf cap must stay <= 2 MiB after 5 MiB Mongo spill (got %d)", encCap)

	// Hydrate all three concurrently and verify byte-identical restoration.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c1 := httpMock.ShallowCopy()
			require.NoError(t, c1.HydrateResponse())
			require.NotNil(t, c1.Spec.HTTPResp)
			require.Equal(t, 200, c1.Spec.HTTPResp.StatusCode)
			require.Equal(t, "true", c1.Spec.HTTPResp.Header["X-Large"])
			require.Equal(t, bigBody, c1.Spec.HTTPResp.Body)

			c2 := binMock.ShallowCopy()
			require.NoError(t, c2.HydrateResponse())
			require.NotNil(t, c2.Spec.HTTPResp)
			require.True(t, c2.Spec.HTTPResp.BodyUndecoded)
			require.Equal(t, models.BinaryBytes(rawBin), c2.Spec.HTTPResp.BodyRaw)

			c3 := mongoMock.ShallowCopy()
			require.NoError(t, c3.HydrateResponse())
			require.Len(t, c3.Spec.MongoResponses, 1)
			msg, ok := c3.Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
			require.True(t, ok)
			require.Equal(t, []string{bigMongoSec}, msg.Sections)
		}()
	}
	wg.Wait()

	// 4. ENOSPC mid-stream leaves the large mock untouched and d.offset unchanged.
	diskBefore := d.DiskBytes()
	restore := SetDiskMocksWriteAtForTest(func(f *os.File, b []byte, off int64) (int, error) {
		return 0, syscall.ENOSPC
	})
	defer restore()

	failMock := &models.Mock{
		Name: "http-large-enospc",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/fail"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: bigBody},
		},
	}
	spilled, err = d.SpillResponseInPlace(failMock)
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.False(t, spilled)
	require.NotNil(t, failMock.Spec.HTTPResp, "large mock must keep intact HTTPResp on ENOSPC")
	require.Equal(t, bigBody, failMock.Spec.HTTPResp.Body)
	require.Equal(t, diskBefore, d.DiskBytes(), "failed large write must not advance d.offset")
}

func TestDiskMocks_SpillDeferredENOSPC_LeavesAllPendingMocksIntact(t *testing.T) {
	// Zero in-memory budget forces every spilled response to go through the
	// 1 MiB deferred write buffer on d.f.
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	// Allow ~1.2 MiB of disk writes (first 1 MiB batch + tiny gob lesson succeeds;
	// second 1 MiB batch hits ENOSPC).
	const maxDiskBytes = 1200 << 10
	var written atomic.Int64
	restore := SetDiskMocksWriteAtForTest(func(f *os.File, b []byte, off int64) (int, error) {
		if written.Load()+int64(len(b)) > maxDiskBytes {
			return 0, syscall.ENOSPC
		}
		n, wErr := f.WriteAt(b, off)
		written.Add(int64(n))
		return n, wErr
	})
	defer restore()

	pad := strings.Repeat("P", 64*1024)
	mocks := make([]*models.Mock, 40)
	for i := range mocks {
		mocks[i] = &models.Mock{
			Name: "deferred-http-" + time.Duration(i).String(),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/d"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: pad + string(rune('a'+(i%26)))},
			},
		}
	}

	var committedAll []*models.Mock
	var failIdx = -1
	var sawQueued bool
	for i, m := range mocks {
		queued, committed, sErr := d.SpillResponseDeferred(m)
		committedAll = append(committedAll, committed...)
		if sErr != nil {
			require.ErrorIs(t, sErr, syscall.ENOSPC)
			failIdx = i
			break
		}
		if queued {
			sawQueued = true
			// While queued in pendingSpills, the mock's HTTPResp MUST remain intact in RAM.
			require.NotNil(t, m.Spec.HTTPResp, "queued mock %d must keep HTTPResp until batch write succeeds", i)
			require.False(t, m.HasSpilledResponse(), "queued mock %d must not be marked spilled before write succeeds", i)
		}
	}

	require.True(t, sawQueued, "deferred spill must buffer mocks in pendingSpills before flushing")
	require.Greater(t, failIdx, 0, "second batch must hit ENOSPC")
	require.Greater(t, len(committedAll), 0, "first 1 MiB batch must have committed before ENOSPC")
	require.False(t, d.HasPendingSpills(), "ENOSPC rollback must clear pendingSpills")
	require.NoError(t, d.Flush(), "Flush must succeed with zero stranded bytes after ENOSPC rollback")
	require.Equal(t, written.Load(), d.DiskBytes(), "d.offset must rewind cleanly to durable disk bytes on ENOSPC")

	committedSet := make(map[*models.Mock]bool, len(committedAll))
	for _, cm := range committedAll {
		committedSet[cm] = true
	}

	// Verify EVERY committed mock hydrates identically, and EVERY non-committed
	// mock (including all pending mocks from the failed batch) still has its
	// original HTTPResp completely intact in RAM.
	for i, m := range mocks {
		wantBody := pad + string(rune('a'+(i%26)))
		if committedSet[m] {
			require.Nil(t, m.Spec.HTTPResp, "committed mock %d should have cleared HTTPResp", i)
			require.True(t, m.HasSpilledResponse())
			cp := m.ShallowCopy()
			require.NoError(t, cp.HydrateResponse())
			require.NotNil(t, cp.Spec.HTTPResp)
			require.Equal(t, wantBody, cp.Spec.HTTPResp.Body)
		} else {
			require.NotNil(t, m.Spec.HTTPResp, "uncommitted/rolled-back mock %d must keep intact HTTPResp", i)
			require.False(t, m.HasSpilledResponse(), "rolled-back mock %d must not have hydrator installed", i)
			require.Equal(t, wantBody, m.Spec.HTTPResp.Body)
		}
	}
}

func TestDiskMocks_SpillDeferred_ConcurrentReadDoesNotCommitOrRace(t *testing.T) {
	// Zero in-memory budget forces every spill to d.f so deferred pendingSpills
	// coexist in d.fileBuf alongside already-committed durable records on disk.
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	pad := strings.Repeat("C", 64*1024)
	committedMock := &models.Mock{
		Name: "committed-before-pending",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/committed"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "committed:" + pad},
		},
	}
	spilled, err := d.SpillResponseInPlace(committedMock)
	require.NoError(t, err)
	require.True(t, spilled)

	// Queue a deferred spill in d.fileBuf without flushing.
	pendingMock := &models.Mock{
		Name: "queued-pending",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/pending"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "pending:" + pad},
		},
	}
	queued, committed, err := d.SpillResponseDeferred(pendingMock)
	require.NoError(t, err)
	require.True(t, queued)
	require.Empty(t, committed)
	require.True(t, d.HasPendingSpills())

	// Even if WriteAt would fail with ENOSPC right now, hydrating an already-
	// committed mock must NOT flush d.fileBuf, must NOT commit pendingMock, and
	// must succeed cleanly under -race while the caller reads pendingMock.Spec.HTTPResp.
	restore := SetDiskMocksWriteAtForTest(func(f *os.File, b []byte, off int64) (int, error) {
		return 0, syscall.ENOSPC
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 32; i++ {
			cp := committedMock.ShallowCopy()
			require.NoError(t, cp.HydrateResponse())
			require.NotNil(t, cp.Spec.HTTPResp)
			require.Equal(t, "committed:"+pad, cp.Spec.HTTPResp.Body)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 32; i++ {
			// Safe because read path never clears pendingMock.Spec.HTTPResp.
			require.NotNil(t, pendingMock.Spec.HTTPResp)
			require.Equal(t, "pending:"+pad, pendingMock.Spec.HTTPResp.Body)
		}
	}()
	wg.Wait()
	restore()

	require.True(t, d.HasPendingSpills(), "read path must never silently flush or commit pendingSpills")
	require.NotNil(t, pendingMock.Spec.HTTPResp)

	flushed, err := d.FlushPendingSpills()
	require.NoError(t, err)
	require.Equal(t, []*models.Mock{pendingMock}, flushed)
	require.Nil(t, pendingMock.Spec.HTTPResp)
	cpPending := pendingMock.ShallowCopy()
	require.NoError(t, cpPending.HydrateResponse())
	require.Equal(t, "pending:"+pad, cpPending.Spec.HTTPResp.Body)
}

func TestDiskMocks_SpillDeferred_ENOSPCRollbackClampsFreshFrom(t *testing.T) {
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	pad := strings.Repeat("R", 64*1024)
	m1 := &models.Mock{
		Name: "m1-before-rewind",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/1"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "1:" + pad},
		},
	}
	queued, _, err := d.SpillResponseDeferred(m1)
	require.NoError(t, err)
	require.True(t, queued)

	// Simulate an encoder reset that sets freshFrom to the buffered offset
	// before a subsequent flush fails with ENOSPC and rewinds d.offset.
	d.mu.Lock()
	d.records.enc = nil
	d.records.seenTypes = nil
	d.records.freshFrom = d.offset
	d.mu.Unlock()

	restore := SetDiskMocksWriteAtForTest(func(f *os.File, b []byte, off int64) (int, error) {
		return 0, syscall.ENOSPC
	})
	_, flushErr := d.FlushPendingSpills()
	restore()
	require.ErrorIs(t, flushErr, syscall.ENOSPC)

	// Subsequent standalone record written at the rewound offset must have
	// freshFrom <= d.offset so decodeRecord decodes it as a fresh gob stream.
	d.mu.Lock()
	require.LessOrEqual(t, d.records.freshFrom, d.offset)
	d.mu.Unlock()

	m2 := &models.Mock{
		Name: "m2-after-rewind",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/2"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "2:" + pad},
		},
	}
	spilled, err := d.SpillResponseInPlace(m2)
	require.NoError(t, err)
	require.True(t, spilled)
	cp2 := m2.ShallowCopy()
	require.NoError(t, cp2.HydrateResponse())
	require.NotNil(t, cp2.Spec.HTTPResp)
	require.Equal(t, "2:"+pad, cp2.Spec.HTTPResp.Body)
}

func TestDiskMocks_SpillLargeBeforeBudgetExhausted_PreservesMemEndInvariant(t *testing.T) {
	// Budget (16 MiB) exceeds largeSpillStreamThreshold (4 MiB): spilling a
	// 5 MiB HTTP response writes directly to d.f while d.offset < d.budget.
	// Subsequent small HTTP/Mongo records must go to d.f rather than advancing
	// d.memEnd past the 5 MiB disk-resident record or overwriting it.
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 16<<20)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()

	bigBody := strings.Repeat("B", 5<<20)
	mBig := &models.Mock{
		Name: "http-big-5m",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/big"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: bigBody},
		},
	}
	_, _, err = d.SpillResponseDeferred(mBig)
	require.NoError(t, err)

	smallPad := strings.Repeat("S", 16*1024)
	mSmallHTTP := &models.Mock{
		Name: "http-small-after-big",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/small"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "small:" + smallPad},
		},
	}
	_, _, err = d.SpillResponseDeferred(mSmallHTTP)
	require.NoError(t, err)

	mongoDoc := strings.Repeat("M", 16*1024)
	mSmallMongo := &models.Mock{
		Name: "mongo-small-after-big",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoResponses: []models.MongoResponse{{
				Header:  &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{Sections: []string{mongoDoc}},
			}},
		},
	}
	_, _, err = d.SpillResponseDeferred(mSmallMongo)
	require.NoError(t, err)

	// Spill enough additional 1 MiB HTTP responses to push d.offset well past
	// the 16 MiB budget so any broken memEnd would overwrite file offset 0.
	extraBody := strings.Repeat("E", 1<<20)
	extras := make([]*models.Mock, 14)
	for i := range extras {
		extras[i] = &models.Mock{
			Name: "http-extra-" + time.Duration(i).String(),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/extra"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: extraBody},
			},
		}
		_, _, err = d.SpillResponseDeferred(extras[i])
		require.NoError(t, err)
	}
	_, err = d.FlushPendingSpills()
	require.NoError(t, err)

	// Every record — especially mBig written first to d.f — must hydrate intact.
	cpBig := mBig.ShallowCopy()
	require.NoError(t, cpBig.HydrateResponse())
	require.NotNil(t, cpBig.Spec.HTTPResp)
	require.Equal(t, bigBody, cpBig.Spec.HTTPResp.Body)

	cpSmall := mSmallHTTP.ShallowCopy()
	require.NoError(t, cpSmall.HydrateResponse())
	require.NotNil(t, cpSmall.Spec.HTTPResp)
	require.Equal(t, "small:"+smallPad, cpSmall.Spec.HTTPResp.Body)

	cpMongo := mSmallMongo.ShallowCopy()
	require.NoError(t, cpMongo.HydrateResponse())
	require.Len(t, cpMongo.Spec.MongoResponses, 1)

	for i, em := range extras {
		cp := em.ShallowCopy()
		require.NoError(t, cp.HydrateResponse(), "extra mock %d", i)
		require.NotNil(t, cp.Spec.HTTPResp)
		require.Equal(t, extraBody, cp.Spec.HTTPResp.Body)
	}
}
