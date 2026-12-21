package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// test.ignoreOrdering (default true) continues to work: when ignoreOrdering is
// true, a reordered JSON response array still matches; when ignoreOrdering is
// false, arrays are compared strictly in order and a reorder fails.
func TestMatch_ProvenSwitchComparesArraysInOrder(t *testing.T) {
	tc := &models.TestCase{Name: "reordered", HTTPResp: models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       `{"items":[{"id":1},{"id":2}],"tags":["a","b"]}`,
	}}
	actual := func() *models.HTTPResp {
		return &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       `{"items":[{"id":2},{"id":1}],"tags":["b","a"]}`,
		}
	}

	if ok, _ := Match(tc, actual(), nil, true, false, zap.NewNop(), false); !ok {
		t.Fatal("ignoreOrdering=true: a reordered response array must still match")
	}
	if ok, _ := Match(tc, actual(), nil, false, false, zap.NewNop(), false); ok {
		t.Fatal("ignoreOrdering=false: a reordered response array matched; arrays must be compared in order")
	}
}
