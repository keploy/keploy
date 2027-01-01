package http

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// The matcher reads the body from its source: a recorded response whose body
// is held as frames compares as the flat body those frames make.
func TestMatchReadsFramesSourceBody(t *testing.T) {
	body := "{\"n\":1}\n{\"n\":2}"
	tc := &models.TestCase{
		Name: "stream",
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/x-ndjson", "Content-Length": "15"},
			StreamBody: []models.HTTPStreamChunk{
				{TS: time.Unix(1, 0), Data: []models.HTTPStreamDataField{{Key: "raw", Value: `{"n":1}`}}},
				{TS: time.Unix(2, 0), Data: []models.HTTPStreamDataField{{Key: "raw", Value: `{"n":2}`}}},
			},
		},
	}
	actual := &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/x-ndjson", "Content-Length": "15"},
		Body:       body,
	}
	ok, _ := Match(tc, actual, nil, true, false, zap.NewNop(), false)
	assert.True(t, ok)
}
