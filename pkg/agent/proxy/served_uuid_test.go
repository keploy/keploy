package proxy

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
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

	var consumed [nMocks]atomic.Bool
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
					if mm.DeleteFilteredMock(*mocks[idx]) {
						consumed[idx].Store(true)
					}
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

	// Ensure at least one consume settles deterministically in test-final if
	// every concurrent worker hit pool-only transitions, then verify every
	// consumed mock's UUID is noted in Variables().
	for i := range consumed {
		if !consumed[i].Load() && mm.DeleteFilteredMock(*mocks[i]) {
			consumed[i].Store(true)
			break
		}
	}

	const recA = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
	notedCount := 0
	for i := range consumed {
		if !consumed[i].Load() {
			continue
		}
		notedCount++
		id := fmt.Sprintf("9e9d3bbb-4711-47d4-b6ac-%012x", i+1)
		b := variables.Binding{Name: "appId", Value: id, Recorded: recA, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, _ := mm.Variables().MintedWhy(b, nil); !strings.HasPrefix(why, "minted value reused:") {
			t.Errorf("consumed mock %d uuid %s was not noted in Variables(): why=%q", i, id, why)
		}
	}
	if notedCount == 0 {
		t.Fatal("expected at least one concurrent consume to succeed")
	}
}

// MatchReadThrough must note served v4 UUIDs from both resident and
// disk-spilled (>=8 KiB) session read-through mocks onto MockManager.Variables().
func TestMockManager_MatchReadThroughNotesSpilledAndResidentUUIDs(t *testing.T) {
	const (
		recA      = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		resUUID   = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		spillUUID = "9e9d3bbb-4711-47d4-b6ac-ee2563308712"
	)
	for _, spilled := range []bool{false, true} {
		name := "resident"
		id := resUUID
		if spilled {
			name = "spilled"
			id = spillUUID
		}
		t.Run(name, func(t *testing.T) {
			t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
			body := `{"id":"` + id + `","pad":"` + strings.Repeat("a", 9*1024) + `"}`
			rtMock := rtTestHTTPMock("mock-rt-"+name, "/config/"+name, body, t0)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.NewVariableSet()
			mm.SetMocksWithWindow(nil, []*models.Mock{rtMock}, models.BaseTime, t0.Add(time.Hour))
			if spilled {
				rtMock.Spec.HTTPResp = nil
				rtMock.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
					return &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       body,
					}, nil, nil
				}, int64(len(body)), sha256.Sum256([]byte(body)))
				if !rtMock.HasSpilledResponse() {
					t.Fatal("setup error: spilled read-through mock must report HasSpilledResponse() == true")
				}
			}
			mm.Variables().Start(nil)

			live := &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{"destAddr": "cfg.internal:8080"},
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://cfg.internal:8080/config/" + name,
						Header: map[string]string{"Host": "cfg.internal:8080"},
					},
				},
			}
			served, ok := mm.MatchReadThrough(live)
			if !ok || served == nil || served.Spec.HTTPResp == nil {
				t.Fatalf("MatchReadThrough(%s) = (%v, %v); want hydrated served mock", name, served, ok)
			}
			if spilled && !rtMock.HasSpilledResponse() {
				t.Fatal("MatchReadThrough mutated pooled spilled read-through mock in place")
			}

			b := variables.Binding{
				Name: "appId", Value: id, Recorded: recA,
				Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4,
			}
			why, with := mm.Variables().MintedWhy(b, nil)
			if !strings.HasPrefix(why, "minted value reused:") || with.Mock != rtMock.Name {
				t.Fatalf("%s read-through served UUID was not noted: MintedWhy=(%q, %+v)", name, why, with)
			}
		})
	}
}

// Verify MySQL text/binary rows, Generic text, and Mongo OP_REPLY mocks served
// through MockManager consume doors also note their response v4 UUIDs.
func TestMockManager_ConsumeDoorsNoteMySQLGenericAndOpReplyUUIDs(t *testing.T) {
	const (
		recA      = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		mysqlTxt  = "11223344-5566-4777-8888-99aabbccddee"
		mysqlBin  = "22334455-6677-4888-9999-aabbccddeeff"
		genTxt    = "33445566-7788-4999-aaaa-bbccddeeff00"
		opReplyID = "44556677-8899-4aaa-bbbb-ccddeeff0011"
	)
	rawBin, _ := hex.DecodeString(strings.ReplaceAll(mysqlBin, "-", ""))
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	mocks := []*models.Mock{
		{
			Name: "mock-mysql-txt", Kind: models.MySQL,
			TestModeInfo: models.TestModeInfo{ID: 1, SortOrder: 1, IsFiltered: true, Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				ReqTimestampMock: t0, ResTimestampMock: t0.Add(time.Millisecond),
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: mysqlTxt}}}}},
				}}},
			},
		},
		{
			Name: "mock-mysql-bin", Kind: models.MySQL,
			TestModeInfo: models.TestModeInfo{ID: 2, SortOrder: 2, IsFiltered: true, Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				ReqTimestampMock: t0, ResTimestampMock: t0.Add(time.Millisecond),
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Message: &mysql.BinaryProtocolResultSet{Rows: []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Value: rawBin}}}}},
				}}},
			},
		},
		{
			Name: "mock-gen-txt", Kind: models.GENERIC,
			TestModeInfo: models.TestModeInfo{ID: 3, SortOrder: 3, IsFiltered: true, Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				ReqTimestampMock: t0, ResTimestampMock: t0.Add(time.Millisecond),
				GenericResponses: []models.Payload{{Message: []models.OutputBinary{{Type: "utf-8", Data: "VAL " + genTxt}}}},
			},
		},
		{
			Name: "mock-mongo-opreply", Kind: models.Mongo,
			TestModeInfo: models.TestModeInfo{ID: 4, SortOrder: 4, IsFiltered: true, Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				ReqTimestampMock: t0, ResTimestampMock: t0.Add(time.Millisecond),
				MongoResponses: []models.MongoResponse{{Message: &models.MongoOpReply{Documents: []string{`{"_id":"` + opReplyID + `"}`}}}},
			},
		},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.NewVariableSet()
	mm.SetScopeMocks(mocks, nil, true)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.OpenExactTest("test-1", mocks, nil)
	for _, mk := range mocks {
		if !mm.DeleteFilteredMock(*mk) {
			t.Fatalf("DeleteFilteredMock(%s) returned false", mk.Name)
		}
	}
	for _, want := range []struct{ id, mock string }{
		{mysqlTxt, "mock-mysql-txt"},
		{mysqlBin, "mock-mysql-bin"},
		{genTxt, "mock-gen-txt"},
		{opReplyID, "mock-mongo-opreply"},
	} {
		b := variables.Binding{Name: "id", Value: want.id, Recorded: recA, Mock: "mock-c", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, with := mm.Variables().MintedWhy(b, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != want.mock {
			t.Errorf("%s: MintedWhy=(%q, %+v); want refused naming %s", want.mock, why, with, want.mock)
		}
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

// Verify background recordings settled through consumeUnsetBackground (when
// KEPLOY_PROVEN is unset on a set armed with ServeExactBackground) still note
// their response v4 UUIDs across both consumeAt (UpdateUnFilteredMock) and
// consumeValueAt (DeleteFilteredMock / DeleteStartupMock / MarkMockAsUsed).
func TestMockManager_UnsetBackgroundConsumeDoorsNoteUUIDs(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	const (
		recA    = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		atUUID  = "55667788-99aa-4bbb-8ccc-ddeeff001122"
		valUUID = "66778899-aabb-4ccc-9ddd-eeff00112233"
		mkUUID  = "778899aa-bbcc-4ddd-aeee-ff0011223344"
	)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	bgAt := &models.Mock{
		Name:         "mock-bg-at",
		Kind:         models.PostgresV3,
		TestModeInfo: models.TestModeInfo{ID: 1, SortOrder: 1, IsFiltered: true, Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Response: &models.PostgresV3Response{
						Rows: []models.PostgresV3Cells{{{Value: atUUID}}},
					},
				},
			},
		},
	}
	bgVal := &models.Mock{
		Name:         "mock-bg-val",
		Kind:         models.GENERIC,
		TestModeInfo: models.TestModeInfo{ID: 2, SortOrder: 2, IsFiltered: true, Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(2 * time.Millisecond),
			ResTimestampMock: t0.Add(3 * time.Millisecond),
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: "utf-8",
					Data: "entity:" + valUUID,
				}},
			}},
		},
	}
	bgMark := &models.Mock{
		Name:         "mock-bg-mark",
		Kind:         models.HTTP2,
		TestModeInfo: models.TestModeInfo{ID: 3, SortOrder: 3, IsFiltered: true, Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(4 * time.Millisecond),
			ResTimestampMock: t0.Add(5 * time.Millisecond),
			HTTP2Resp: &models.HTTP2Resp{
				StatusCode: 200,
				Body:       `{"id":"` + mkUUID + `"}`,
			},
		},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.NewVariableSet()
	mm.SetScopeMocks([]*models.Mock{bgAt, bgVal, bgMark}, nil, true)
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bgAt.Name}, []string{bgVal.Name, bgMark.Name})
	mm.Variables().Start(nil)

	if mm.ExactServing() {
		t.Fatal("setup error: expected ExactServing() == false with KEPLOY_PROVEN unset")
	}

	if !mm.UpdateUnFilteredMock(bgAt, bgAt) {
		t.Fatal("UpdateUnFilteredMock(bgAt) returned false")
	}
	if !mm.DeleteFilteredMock(*bgVal) {
		t.Fatal("DeleteFilteredMock(bgVal) returned false")
	}
	if !mm.MarkMockAsUsed(*bgMark) {
		t.Fatal("MarkMockAsUsed(bgMark) returned false")
	}

	for _, tc := range []struct {
		mock string
		uuid string
	}{
		{bgAt.Name, atUUID},
		{bgVal.Name, valUUID},
		{bgMark.Name, mkUUID},
	} {
		b := variables.Binding{
			Name: "appId", Value: tc.uuid, Recorded: recA,
			Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4,
		}
		why, with := mm.Variables().MintedWhy(b, nil)
		if !strings.HasPrefix(why, "minted value reused:") || with.Mock != tc.mock {
			t.Fatalf("%s unset-background response UUID %s was not noted: MintedWhy=(%q, %+v)", tc.mock, tc.uuid, why, with)
		}
	}
}
