package proxy

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

// Every mock served through MockManager's consume doors (both exact serving
// and non-exact serving, across Postgres, HTTP headers, Mongo $binary subtype
// 04, etc.) must note its response v4 UUIDs into MockManager.Variables() after
// releasing exact.round.mu so later fresh uuid4 and uuid4-base64 binds cannot
// reuse an already-served id.
func TestMockManager_ConsumeDoorsNoteUUIDsAcrossProtocols(t *testing.T) {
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

	makeMocks := func() (*models.Mock, *models.Mock, *models.Mock) {
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		pgMock := &models.Mock{
			Name:         "mock-pg-select",
			Kind:         models.PostgresV3,
			TestModeInfo: models.TestModeInfo{ID: 1, SortOrder: 1, IsFiltered: true, Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(time.Millisecond),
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
			Name:         "mock-http-redirect",
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{ID: 2, SortOrder: 2, IsFiltered: true, Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(time.Second),
				ResTimestampMock: t0.Add(time.Second + time.Millisecond),
				HTTPResp: &models.HTTPResp{
					StatusCode: 302,
					Header:     map[string]string{"Location": "https://store/items/" + hdrUUID},
				},
			},
		}
		mongoBinMock := &models.Mock{
			Name:         "mock-mongo-bin-find",
			Kind:         models.Mongo,
			TestModeInfo: models.TestModeInfo{ID: 3, SortOrder: 3, IsFiltered: false, Lifetime: models.LifetimeSession},
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2 * time.Second),
				ResTimestampMock: t0.Add(2*time.Second + time.Millisecond),
				MongoResponses: []models.MongoResponse{{
					Message: &models.MongoOpMessage{
						Sections: []string{`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":{"$binary":{"base64":"` + mongoB64 + `","subType":"04"}}}]},"ok":{"$numberDouble":"1.0"}} }`},
					},
				}},
			},
		}
		return pgMock, httpHdrMock, mongoBinMock
	}

	for _, exact := range []bool{true, false} {
		mode := "non_exact"
		if exact {
			mode = "exact"
		}
		t.Run(mode, func(t *testing.T) {
			if exact {
				t.Setenv(provenswitch.Env, "1")
			} else {
				t.Setenv(provenswitch.Env, "")
			}
			pgMock, httpHdrMock, mongoBinMock := makeMocks()
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.NewVariableSet()
			if exact {
				mm.SetScopeMocks([]*models.Mock{pgMock, httpHdrMock}, []*models.Mock{mongoBinMock}, true)
				mm.ServeExactPool(models.PoolKeyNone, []string{mongoBinMock.Name})
				mongoCopy := *mongoBinMock
				if !mm.UpdateUnFilteredMock(mongoBinMock, &mongoCopy) {
					t.Fatalf("%s: UpdateUnFilteredMock(mongoBinMock) returned false", mode)
				}
				mm.OpenExactTest("test-1", []*models.Mock{pgMock, httpHdrMock}, nil)
			} else {
				mm.SetFilteredMocks([]*models.Mock{pgMock, httpHdrMock})
				mm.SetUnFilteredMocks([]*models.Mock{mongoBinMock})
				mm.Variables().Start(nil)
				mongoCopy := *mongoBinMock
				if !mm.UpdateUnFilteredMock(mongoBinMock, &mongoCopy) {
					t.Fatalf("%s: UpdateUnFilteredMock(mongoBinMock) returned false", mode)
				}
			}

			if !mm.DeleteFilteredMock(*pgMock) {
				t.Fatalf("%s: DeleteFilteredMock(pgMock) returned false", mode)
			}
			if !mm.DeleteFilteredMock(*httpHdrMock) {
				t.Fatalf("%s: DeleteFilteredMock(httpHdrMock) returned false", mode)
			}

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
						t.Errorf("%s/%s: MintedWhy = (%q, %+v); want refused naming %s", mode, tc.name, why, with, tc.wantMock)
					}
					if _, _, _, ok := mm.Variables().BindAll(mm.Variables().Gen(), []variables.Binding{b}); ok {
						t.Errorf("%s/%s: BindAll accepted reused served id", mode, tc.name)
					}
				})
			}
		})
	}
}

// Regression test for lock-order inversion (ABBA deadlock): OpenExactTest /
// ServeExactTest / ServeExactPool acquire m.vars.mu -> exact.round.mu, whereas
// exactConsumeAt acquires exact.round.mu. Noting served UUIDs into m.vars MUST
// run after exact.round.mu is released so concurrent view transitions and
// consumes never deadlock or race.
func TestMockManager_NoteServedMock_ConcurrentOpenExactTestNoDeadlock(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	const nMocks = 64
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, nMocks)
	for i := range mocks {
		id := fmt.Sprintf("9e9d3bbb-4711-47d4-b6ac-%012x", i+1)
		mocks[i] = &models.Mock{
			Name:         fmt.Sprintf("mock-conc-%d", i),
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{ID: i + 1, SortOrder: int64(i + 1), IsFiltered: true, Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: t0.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"id":"` + id + `"}`,
				},
			},
		}
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.NewVariableSet()
	mm.SetScopeMocks(mocks, nil, true)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.OpenExactTest("test-0", mocks, nil)

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Add(3)
		// Goroutine 1: repeatedly rotates exact views (m.vars.mu -> exact.round.mu).
		go func() {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				mm.OpenExactTest(fmt.Sprintf("test-%d", i%4), mocks, nil)
				mm.ServeExactPool(models.PoolKeyNone, nil)
			}
			mm.OpenExactTest("test-final", mocks, nil)
		}()
		// Goroutines 2 & 3: hammer exactConsumeAt on mocks carrying response UUIDs.
		for w := 0; w < 2; w++ {
			go func(worker int) {
				defer wg.Done()
				for i := 0; i < nMocks; i++ {
					idx := (i + worker*17) % nMocks
					mm.DeleteFilteredMock(*mocks[idx])
				}
			}(w)
		}
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock detected between OpenExactTest and exactConsumeAt/noteServedMock")
	}
}

// Guards Table.notedMocks against two fail-open poisoning bugs:
//  1. Starting a new test set (NewVariableSet / Table.NewSet) MUST clear
//     notedMocks so a mock name reused in the next test set (e.g. "mock-0")
//     with a different response UUID is still scanned and refused on reuse.
//  2. Consuming a disk-spilled mock (HasSpilledResponse() == true) MUST NOT
//     memoize its name in notedMocks while its response is elided, so noting
//     the hydrated copy afterwards still records its response UUIDs.
func TestMockManager_NoteServedMock_NewSetAndSpilledResponseGuards(t *testing.T) {
	const (
		recA  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		uuid1 = "9e9d3bbb-4711-47d4-b6ac-ee2563308712"
		uuid2 = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)

	t.Run("new_set_clears_notedMocks_for_same_mock_name", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		mkHTTP := func(id string) *models.Mock {
			return &models.Mock{
				Name:         "mock-0",
				Kind:         models.HTTP,
				TestModeInfo: models.TestModeInfo{ID: 1, SortOrder: 1, IsFiltered: true, Lifetime: models.LifetimePerTest},
				Spec: models.MockSpec{
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + id + `"}`},
				},
			}
		}

		// Set 0 serves "mock-0" with uuid1.
		m0 := mkHTTP(uuid1)
		mm.NewVariableSet()
		mm.SetScopeMocks([]*models.Mock{m0}, nil, true)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.OpenExactTest("test-1", []*models.Mock{m0}, nil)
		if !mm.DeleteFilteredMock(*m0) {
			t.Fatal("set 0: DeleteFilteredMock failed")
		}

		// Set 1 reuses mock name "mock-0" with a different response uuid2.
		m1 := mkHTTP(uuid2)
		mm.NewVariableSet()
		mm.SetScopeMocks([]*models.Mock{m1}, nil, true)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.OpenExactTest("test-1", []*models.Mock{m1}, nil)
		if !mm.DeleteFilteredMock(*m1) {
			t.Fatal("set 1: DeleteFilteredMock failed")
		}

		b := variables.Binding{
			Name: "appId", Value: uuid2, Recorded: recA,
			Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4,
		}
		why, with := mm.Variables().MintedWhy(b, nil)
		if !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-0" {
			t.Fatalf("set 1 mock-0 response uuid2 was not noted after NewVariableSet: MintedWhy=(%q, %+v)", why, with)
		}
	})

	t.Run("spilled_response_does_not_poison_notedMocks_before_hydration", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		spilled := &models.Mock{
			Name:         "mock-spilled",
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{ID: 1, SortOrder: 1, IsFiltered: true, Lifetime: models.LifetimePerTest},
			Spec:         models.MockSpec{}, // elided while spilled
		}
		spilled.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
			return &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + uuid2 + `"}`}, nil, nil
		})
		if !spilled.HasSpilledResponse() {
			t.Fatal("setup error: spilled mock must report HasSpilledResponse() == true")
		}

		mm.NewVariableSet()
		mm.SetScopeMocks([]*models.Mock{spilled}, nil, true)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.OpenExactTest("test-1", []*models.Mock{spilled}, nil)
		if !mm.DeleteFilteredMock(*spilled) {
			t.Fatal("DeleteFilteredMock(spilled) returned false")
		}

		// Now the parser notes the hydrated response copy for the same mock name.
		hydratedSpec := models.MockSpec{
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + uuid2 + `"}`},
		}
		mm.Variables().NoteServedSpec(spilled.Name, &hydratedSpec)

		b := variables.Binding{
			Name: "appId", Value: uuid2, Recorded: recA,
			Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4,
		}
		why, with := mm.Variables().MintedWhy(b, nil)
		if !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-spilled" {
			t.Fatalf("spilled consume poisoned notedMocks before hydration: MintedWhy=(%q, %+v)", why, with)
		}
	})
}
