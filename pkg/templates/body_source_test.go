package templates

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
)

func TestExpectedNoAnswer_DerivesBodyFromRenderedFrames(t *testing.T) {
	r := newRun(t, map[string]interface{}{"id": "usr_1"})
	exp := models.HTTPResp{
		Header: map[string]string{"Content-Type": "application/x-ndjson"},
		StreamBody: []models.HTTPStreamChunk{
			{Data: []models.HTTPStreamDataField{{Key: "raw", Value: `{"user":"{{string .id}}"}`}}},
			{Data: []models.HTTPStreamDataField{{Key: "raw", Value: `{"tick":1}`}}},
		},
	}
	got := r.ExpectedNoAnswer(exp)
	require.Len(t, got.StreamBody, 2)
	assert.Equal(t, `{"user":"usr_1"}`, got.StreamBody[0].Data[0].Value)
	assert.Equal(t, "{\"user\":\"usr_1\"}\n{\"tick\":1}", got.Body)
	assert.Empty(t, exp.Body, "the test case's body is not changed")
}

func TestExpected_RendersFramesAsTheSource(t *testing.T) {
	r := newRun(t, map[string]interface{}{"id": "usr_1"})
	exp := models.HTTPResp{
		Header: map[string]string{"Content-Type": "application/x-ndjson"},
		StreamBody: []models.HTTPStreamChunk{
			{Data: []models.HTTPStreamDataField{{Key: "raw", Value: `{"user":"{{string .id}}"}`}}},
		},
	}
	res := r.Expected(exp, models.HTTPResp{}, ExpectOptions{})
	require.Len(t, res.Resp.StreamBody, 1)
	assert.Equal(t, `{"user":"usr_1"}`, res.Resp.StreamBody[0].Data[0].Value)
	assert.Equal(t, `{"user":"usr_1"}`, res.Resp.Body)
}
