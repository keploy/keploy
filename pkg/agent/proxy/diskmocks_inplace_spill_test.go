package proxy

import (
	"strings"
	"sync"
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

		gotBytes, gotDigest, ok := m.ResponseDigest()
		require.True(t, ok)
		require.Equal(t, wantBytes, gotBytes)
		require.Equal(t, wantDigest, gotDigest)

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
		gotSize, gotDigest := models.ResponsePayloadDigest(m)
		require.Equal(t, origSize, gotSize)
		require.Equal(t, origDigest, gotDigest)

		// Hydrate twice on independent ShallowCopies: both must equal original byte-for-byte.
		for pass := 0; pass < 2; pass++ {
			cp := m.ShallowCopy()
			require.NoError(t, cp.HydrateResponse())
			require.NotNil(t, cp.Spec.HTTPResp)
			require.Equal(t, 201, cp.Spec.HTTPResp.StatusCode)
			require.Equal(t, "Created", cp.Spec.HTTPResp.StatusMessage)
			require.Equal(t, origHeaders, cp.Spec.HTTPResp.Header)
			require.Equal(t, origBody, cp.Spec.HTTPResp.Body)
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
		gotSize, gotDigest := models.ResponsePayloadDigest(m)
		require.Equal(t, origSize, gotSize)
		require.Equal(t, origDigest, gotDigest)

		cp := m.ShallowCopy()
		require.NoError(t, cp.HydrateResponse())
		require.Equal(t, []models.MongoResponse{tc.resp}, cp.Spec.MongoResponses)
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

	gotSize, gotDigest := models.ResponsePayloadDigest(binMock)
	require.Equal(t, origSize, gotSize)
	require.Equal(t, origDigest, gotDigest)

	cp := binMock.ShallowCopy()
	require.NoError(t, cp.HydrateResponse())
	require.NotNil(t, cp.Spec.HTTPResp)
	require.True(t, cp.Spec.HTTPResp.BodyUndecoded)
	require.Equal(t, models.BinaryBytes(rawBytes), cp.Spec.HTTPResp.BodyRaw)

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
