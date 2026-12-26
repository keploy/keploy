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

	// SetSpilledSize (no eager SHA-256): different lengths fast-reject without
	// invoking the hydrator; equal lengths lazily hydrate and compare accurately.
	hydrates := 0
	makeSizeOnly := func(name, url, body string) *models.Mock {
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
		m.SetSpilledSize(func() (*models.HTTPResp, []models.MongoResponse, error) {
			hydrates++
			cp := *resp
			return &cp, nil, nil
		}, int64(len(body)))
		return m
	}

	sShort := makeSizeOnly("s-short", "http://svc/users/1", strings.Repeat("S", 16*1024))
	sLong := makeSizeOnly("s-long", "http://svc/users/2", strings.Repeat("L", 20*1024))
	require.True(t, ambiguousRedactedURLFits(nil, []*models.Mock{sShort, sLong}, nil, 1))
	require.Equal(t, 0, hydrates, "different recorded byte lengths must fast-reject without hydrating")

	sSameLenDiff := makeSizeOnly("s-diff", "http://svc/users/3", strings.Repeat("D", 16*1024))
	require.True(t, ambiguousRedactedURLFits(nil, []*models.Mock{sShort, sSameLenDiff}, nil, 1))
	require.Equal(t, 2, hydrates, "equal-length digestless spilled mocks must lazily hydrate to detect difference")

	sSameLenEq := makeSizeOnly("s-eq", "http://svc/users/4", strings.Repeat("S", 16*1024))
	require.False(t, ambiguousRedactedURLFits(nil, []*models.Mock{sShort, sSameLenEq}, nil, 1))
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

func TestApplyDynamicEchoes_ClearsSpilledOrigin(t *testing.T) {
	body := `{"requestId":"11111111-2222-4333-8444-555555555555","payload":"` + strings.Repeat("A", 16*1024) + `"}`
	resp := &models.HTTPResp{
		StatusCode: 200,
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       body,
	}
	m := &models.Mock{
		Name: "m-echo-spilled",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "POST", URL: "http://svc/echo"},
		},
	}
	m.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
		cp := *resp
		return &cp, nil, nil
	}, int64(len(body)), sha256.Sum256([]byte(body)))

	hydrated, err := withResponse(m)
	require.NoError(t, err)
	require.NotNil(t, hydrated.SpilledResponseKey(), "unmodified hydrated copy retains shared SpilledResponseKey")

	echoedMock, count := applyDynamicEchoes(nil, hydrated, []dynamicEchoPair{{
		recorded: "11111111-2222-4333-8444-555555555555",
		live:     "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
	}})
	require.Equal(t, 1, count)
	require.Contains(t, echoedMock.Spec.HTTPResp.Body, "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	require.Nil(t, echoedMock.SpilledResponseKey(), "echo-rewritten copy must clear SpilledResponseKey so keptAnswers never caches per-request echoes")
}
