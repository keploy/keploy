package proxy

import (
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

// Every mock served through MockManager (regardless of protocol — Postgres,
// HTTP headers, Mongo $binary subtype 04, etc.) must note its response v4 UUIDs
// into MockManager.Variables() via observeServed / observeServedCopy so later
// fresh uuid4 and uuid4-base64 binds cannot reuse an already-served id.
func TestMockManager_ObserveServedNotesUUIDsAcrossProtocols(t *testing.T) {
	const (
		recA      = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		pgUUID    = "9e9d3bbb-4711-47d4-b6ac-ee2563308712"
		hdrUUID   = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		mongoUUID = "11223344-5566-4777-8888-99aabbccddee"
	)
	toB64 := func(u string) string {
		raw, err := hex.DecodeString(strings.ReplaceAll(u, "-", ""))
		if err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	recAB64 := toB64(recA)
	mongoB64 := toB64(mongoUUID)

	pgMock := &models.Mock{
		Name: "mock-pg-select",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Response: &models.PostgresV3Response{
						Rows:            []models.PostgresV3Cells{{{Value: pgUUID}}},
						CommandComplete: "SELECT 1",
					},
				},
			},
		},
	}
	httpHdrMock := &models.Mock{
		Name: "mock-http-redirect",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPResp: &models.HTTPResp{
				StatusCode: 302,
				Header:     map[string]string{"Location": "https://store/items/" + hdrUUID},
			},
		},
	}
	mongoBinMock := &models.Mock{
		Name: "mock-mongo-bin-find",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{
					Sections: []string{`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":{"$binary":{"base64":"` + mongoB64 + `","subType":"04"}}}]},"ok":{"$numberDouble":"1.0"}} }`},
				},
			}},
		},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	mm.NewVariableSet()
	mm.Variables().Start(nil)

	// Serve via both observeServed (pointer door) and observeServedCopy (by-value door).
	mm.observeServed(pgMock, nil)
	mm.observeServedCopy(*httpHdrMock, nil)
	mm.observeServed(mongoBinMock, nil)

	for _, tc := range []struct {
		name     string
		val      string
		rec      string
		format   string
		wantMock string
	}{
		{"postgres_v3_row_reused", pgUUID, recA, models.VariableFormatUUID4, "mock-pg-select"},
		{"http_location_header_reused", hdrUUID, recA, models.VariableFormatUUID4, "mock-http-redirect"},
		{"mongo_binary_reused_as_text", mongoUUID, recA, models.VariableFormatUUID4, "mock-mongo-bin-find"},
		{"mongo_binary_reused_as_base64", mongoB64, recAB64, models.VariableFormatUUID4Base64, "mock-mongo-bin-find"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := variables.Binding{
				Name: "newId", Value: tc.val, Recorded: tc.rec,
				Mock: "mock-create", Place: "body.id", Format: tc.format,
			}
			why, with := mm.Variables().MintedWhy(b, nil)
			if !strings.HasPrefix(why, "minted value reused:") || with.Mock != tc.wantMock {
				t.Errorf("%s: MintedWhy = (%q, %+v); want refused naming %s", tc.name, why, with, tc.wantMock)
			}
			if _, _, _, ok := mm.Variables().BindAll(mm.Variables().Gen(), []variables.Binding{b}); ok {
				t.Errorf("%s: BindAll accepted reused served id", tc.name)
			}
		})
	}
}
