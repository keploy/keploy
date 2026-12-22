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

	t.Run("spills large HTTP response in place and preserves digest and copy isolation", func(t *testing.T) {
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
		wantBytes, wantDigest := models.ResponsePayloadDigest(m)

		spilled, err := d.SpillResponseInPlace(m)
		require.NoError(t, err)
		require.True(t, spilled)
		require.Nil(t, m.Spec.HTTPResp, "resident HTTPResp must be cleared after in-place spill")
		require.True(t, m.HasSpilledResponse())
		require.Equal(t, 1, d.SpilledResponses())

		gotBytes, gotDigest, ok := m.ResponseDigest()
		require.True(t, ok)
		require.Equal(t, wantBytes, gotBytes)
		require.Equal(t, wantDigest, gotDigest)

		require.NoError(t, d.Flush())
		d.Finalize()

		// Concurrent ShallowCopy + HydrateResponse must succeed and leave the
		// parked original mock unhydrated.
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := m.ShallowCopy()
				require.NoError(t, c.HydrateResponse())
				require.NotNil(t, c.Spec.HTTPResp)
				require.Equal(t, 201, c.Spec.HTTPResp.StatusCode)
				require.Equal(t, "1", c.Spec.HTTPResp.Header["X-Test"])
				require.Equal(t, body, c.Spec.HTTPResp.Body)
			}()
		}
		wg.Wait()
		require.Nil(t, m.Spec.HTTPResp, "original mock must remain parked after copies hydrate")
		require.True(t, m.HasSpilledResponse())
	})

	t.Run("skips small HTTP and read-through mocks", func(t *testing.T) {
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
