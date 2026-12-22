package http

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
)

func TestAmbiguousRedactedURLFits_SpilledMocksWithDifferentBodiesStillAmbiguous(t *testing.T) {
	bodyA := strings.Repeat("A", 16*1024)
	bodyB := strings.Repeat("B", 16*1024)

	makeSpilled := func(name, url, body string) *models.Mock {
		resp := &models.HTTPResp{
			StatusCode: 200,
			Body:       body,
			Header:     map[string]string{"Content-Type": "text/plain"},
		}
		m := &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: "GET", URL: url},
			},
		}
		m.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
			cp := *resp
			return &cp, nil, nil
		}, int64(len(body)), sha256.Sum256([]byte(body)))
		return m
	}

	mA := makeSpilled("m-a", "http://svc/users/alice", bodyA)
	mB := makeSpilled("m-b", "http://svc/users/bob", bodyB)
	require.Nil(t, mA.Spec.HTTPResp)
	require.Nil(t, mB.Spec.HTTPResp)

	// Two spilled mocks with different URLs AND different >= 8 KiB bodies
	// must be detected as ambiguous even though both have Spec.HTTPResp == nil.
	require.True(t, ambiguousRedactedURLFits(nil, []*models.Mock{mA, mB}, nil, 1),
		"spilled HTTP mocks with distinct bodies must remain ambiguous on redacted URLs")

	// Two spilled mocks with different URLs but IDENTICAL answers are not ambiguous.
	mA2 := makeSpilled("m-a2", "http://svc/users/carol", bodyA)
	require.False(t, ambiguousRedactedURLFits(nil, []*models.Mock{mA, mA2}, nil, 1),
		"spilled HTTP mocks with identical answers should not be treated as ambiguous")
}

func TestExpectContinueRefused_HydratedSpilledMockClosesConnection(t *testing.T) {
	resp := &models.HTTPResp{
		StatusCode: 413,
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     map[string]string{"Connection": "close"},
		Body:       strings.Repeat("X", 16*1024),
	}
	m := &models.Mock{
		Name: "m-expect-close",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{models.MetadataExpectContinueRefused: "true"},
			HTTPReq: &models.HTTPReq{
				Method: "POST",
				URL:    "http://svc/upload",
				Header: map[string]string{"Expect": "100-continue", "Content-Length": "4096"},
			},
		},
	}
	m.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
		cp := *resp
		return &cp, nil, nil
	}, int64(len(resp.Body)), sha256.Sum256([]byte(resp.Body)))

	require.True(t, isExpectContinueRefused(m))
	require.False(t, mockResponseClosesConn(m), "unhydrated spilled mock has nil HTTPResp")

	hydrated, err := withResponse(m)
	require.NoError(t, err)
	require.True(t, mockResponseClosesConn(hydrated), "hydrated spilled mock must preserve Connection: close")
}
