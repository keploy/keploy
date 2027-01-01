package http

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
)

// A response whose body is held as frames serves the flat body those frames
// make, even when Body was never filled in.
func TestServedAnswerReadsFramesSourceBody(t *testing.T) {
	stub := &models.Mock{
		Name: "stream",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/x-ndjson"},
				StreamBody: []models.HTTPStreamChunk{
					{TS: time.Unix(1, 0), Data: []models.HTTPStreamDataField{{Key: "raw", Value: `{"n":1}`}}},
					{TS: time.Unix(2, 0), Data: []models.HTTPStreamDataField{{Key: "raw", Value: `{"n":2}`}}},
				},
			},
		},
	}
	wire, err := (&HTTP{}).encodeRecordedAnswer(stub)
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(string(wire), "{\"n\":1}\n{\"n\":2}"), "wire: %q", wire)
}

// Correlation substitution rewrites the frame fields an answer holds, not
// only Body, so the frames do not go stale.
func TestRenderCorrelationsRewritesFrames(t *testing.T) {
	served := &models.Mock{
		Name: "answer",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/x-ndjson"},
				StreamBody: []models.HTTPStreamChunk{
					{TS: time.Unix(1, 0), Data: []models.HTTPStreamDataField{{Key: "raw", Value: `{"id":"REC-1"}`}}},
				},
			},
			Correlations: []models.FieldCorrelation{{
				RequestPath:   "body.id",
				ResponsePaths: []string{"body.id"},
				RecordedValue: "REC-1",
			}},
		},
	}
	got := renderCorrelations(served, map[string]string{"body.id": "LIVE-2"})
	require.NotNil(t, got)
	require.Len(t, got.Spec.HTTPResp.StreamBody, 1)
	assert.Equal(t, `{"id":"LIVE-2"}`, got.Spec.HTTPResp.StreamBody[0].Data[0].Value)
	assert.Equal(t, `{"id":"LIVE-2"}`, got.Spec.HTTPResp.Body)
	assert.Equal(t, `{"id":"REC-1"}`, served.Spec.HTTPResp.StreamBody[0].Data[0].Value, "the pooled mock is not changed")
}
