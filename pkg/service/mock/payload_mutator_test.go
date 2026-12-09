package mock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type mutatorPoolMockDB struct {
	stubMockDB
	filtered   []*models.Mock
	unfiltered []*models.Mock
}

func (d mutatorPoolMockDB) GetFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return d.filtered, nil
}

func (d mutatorPoolMockDB) GetUnFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return d.unfiltered, nil
}

type mutatorProvenInstr struct {
	*runnerInstr
	provenTables int
}

func (m *mutatorProvenInstr) PushProvenTable(context.Context, map[string][]string, map[string][]string, map[string][]string, map[string]string, map[string]string, []models.TestWindow, map[string][]models.GivenValue, map[string][]models.RepeatRead, map[string][]string, []string, map[string][]string, map[string][]models.DeclaredSource, []string, bool) error {
	m.provenTables++
	return nil
}

func writeMutatorMapping(t *testing.T, keployDir string, names ...string) {
	t.Helper()
	body := "version: api.keploy.io/v1beta1\nkind: TestMocksMapping\ntest_set_id: set\ntests:\n    - id: o::TestA\n      dir: o\n      mock_entries:\n"
	for _, n := range names {
		body += "        - name: " + n + "\n"
	}
	if err := os.WriteFile(filepath.Join(keployDir, "set", "mappings.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMockPayloadMutatorRunsBeforeStoreMocksAndFailsClosed(t *testing.T) {
	for _, sw := range []bool{false, true} {
		mode := switchName[sw]

		t.Run(mode+"mutates filtered and unfiltered mocks in memory without modifying mocks.yaml", func(t *testing.T) {
			if sw {
				provenOn(t)
			} else {
				t.Setenv(provenswitch.Env, "")
			}

			repo := t.TempDir()
			t.Chdir(repo)
			keployDir := filepath.Join(repo, "keploy")
			setDir := filepath.Join(keployDir, "set")
			if err := os.MkdirAll(setDir, 0o755); err != nil {
				t.Fatal(err)
			}
			origYAML := "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-0\n"
			mocksPath := filepath.Join(setDir, "mocks.yaml")
			if err := os.WriteFile(mocksPath, []byte(origYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			writeMutatorMapping(t, keployDir, "mock-filtered", "mock-shared", "mock-unfiltered")

			shared := &models.Mock{
				Name: "mock-shared",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc.local/shared"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"val":"old-shared"}`},
				},
			}
			filteredMock := &models.Mock{
				Name: "mock-filtered",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc.local/a"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"val":"old-a"}`},
				},
			}
			unfilteredMock := &models.Mock{
				Name: "mock-unfiltered",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc.local/b"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"val":"old-b"}`},
				},
			}
			connFail := &models.Mock{
				Name: "mock-connfail",
				Kind: models.ConnectionFailure,
			}

			instr := &mutatorProvenInstr{runnerInstr: newRunnerInstr(t)}
			instr.consumedMocks = []models.MockState{{Name: "mock-filtered"}, {Name: "mock-unfiltered"}, {Name: "mock-shared"}}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -p 1 -json ./...")
			cfg.Path = keployDir
			cfg.Mock.OnMiss = "fail"
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })

			db := mutatorPoolMockDB{
				filtered:   []*models.Mock{filteredMock, shared, nil, connFail},
				unfiltered: []*models.Mock{unfilteredMock, shared},
			}
			svc := New(zap.NewNop(), instr, db, mapdb.New(zap.NewNop(), keployDir, ""), nil, nil, cfg)
			setter, ok := svc.(interface {
				SetMockPayloadMutator(func(context.Context, *models.Mock) error)
			})
			if !ok {
				t.Fatalf("mock service %T does not expose SetMockPayloadMutator", svc)
			}

			calls := map[string]int{}
			setter.SetMockPayloadMutator(func(_ context.Context, mk *models.Mock) error {
				calls[mk.Name]++
				if mk.Spec.HTTPResp != nil {
					mk.Spec.HTTPResp.Body = `{"val":"mutated-` + mk.Name + `"}`
				}
				return nil
			})

			if err := svc.Replay(context.Background()); err != nil {
				t.Fatalf("Replay returned error: %v", err)
			}

			if calls["mock-filtered"] != 1 || calls["mock-unfiltered"] != 1 || calls["mock-shared"] != 1 {
				t.Fatalf("unexpected mutator call counts (must visit each unique agent-bound mock once): %+v", calls)
			}
			if calls["mock-connfail"] != 0 {
				t.Fatalf("non-agent-bound error mock must not be passed to mutator, got %d calls", calls["mock-connfail"])
			}

			gotBodies := map[string]string{}
			for _, mk := range instr.stored {
				if mk != nil && mk.Spec.HTTPResp != nil {
					gotBodies[mk.Name] = mk.Spec.HTTPResp.Body
				}
			}
			for _, name := range []string{"mock-filtered", "mock-unfiltered", "mock-shared"} {
				want := `{"val":"mutated-` + name + `"}`
				if gotBodies[name] != want {
					t.Fatalf("StoreMocks received body %q for %s, want %q", gotBodies[name], name, want)
				}
			}
			if sw && instr.provenTables == 0 {
				t.Fatal("proven replay did not push proven table")
			}

			onDisk, err := os.ReadFile(mocksPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(onDisk) != origYAML {
				t.Fatalf("mocks.yaml on disk was modified: got %q, want %q", string(onDisk), origYAML)
			}
		})

		t.Run(mode+"fails closed before StoreMocks, PushProvenTable, and test run when mutator returns an error", func(t *testing.T) {
			if sw {
				provenOn(t)
			} else {
				t.Setenv(provenswitch.Env, "")
			}

			repo := t.TempDir()
			t.Chdir(repo)
			keployDir := filepath.Join(repo, "keploy")
			setDir := filepath.Join(keployDir, "set")
			if err := os.MkdirAll(setDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\nname: mock-0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeMutatorMapping(t, keployDir, "mock-fail")

			instr := &mutatorProvenInstr{runnerInstr: newRunnerInstr(t)}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -p 1 -json ./...")
			cfg.Path = keployDir
			cfg.Mock.OnMiss = "fail"
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })

			db := mutatorPoolMockDB{
				filtered: []*models.Mock{{
					Name: "mock-fail",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc.local/fail"},
						HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{}`},
					},
				}},
			}
			svc := New(zap.NewNop(), instr, db, mapdb.New(zap.NewNop(), keployDir, ""), nil, nil, cfg)
			wantErr := errors.New("REFUSE_TEST_MUTATOR_ABORT")
			svc.(interface {
				SetMockPayloadMutator(func(context.Context, *models.Mock) error)
			}).SetMockPayloadMutator(func(context.Context, *models.Mock) error {
				return wantErr
			})

			err := svc.Replay(context.Background())
			if !errors.Is(err, wantErr) {
				t.Fatalf("Replay error = %v, want %v", err, wantErr)
			}
			if len(instr.stored) != 0 {
				t.Fatalf("StoreMocks must not be called when mutator fails, got %d stored mocks", len(instr.stored))
			}
			if instr.provenTables != 0 {
				t.Fatalf("PushProvenTable must not be called when mutator fails, got %d calls", instr.provenTables)
			}
			if runs, _ := instr.counts(); runs != 0 {
				t.Fatalf("test command must not run when mutator fails, got %d runs", runs)
			}
		})

		t.Run(mode+"SetMockPayloadMutator(nil) clears previously installed mutator through Replay", func(t *testing.T) {
			if sw {
				provenOn(t)
			} else {
				t.Setenv(provenswitch.Env, "")
			}

			repo := t.TempDir()
			t.Chdir(repo)
			keployDir := filepath.Join(repo, "keploy")
			setDir := filepath.Join(keployDir, "set")
			if err := os.MkdirAll(setDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\nname: mock-0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeMutatorMapping(t, keployDir, "mock-clear")

			instr := &mutatorProvenInstr{runnerInstr: newRunnerInstr(t)}
			instr.consumedMocks = []models.MockState{{Name: "mock-clear"}}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -p 1 -json ./...")
			cfg.Path = keployDir
			cfg.Mock.OnMiss = "fail"
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })

			db := mutatorPoolMockDB{
				filtered: []*models.Mock{{
					Name: "mock-clear",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc.local/clear"},
						HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"val":"orig"}`},
					},
				}},
			}
			svc := New(zap.NewNop(), instr, db, mapdb.New(zap.NewNop(), keployDir, ""), nil, nil, cfg)
			setter := svc.(interface {
				SetMockPayloadMutator(func(context.Context, *models.Mock) error)
			})
			called := false
			setter.SetMockPayloadMutator(func(context.Context, *models.Mock) error {
				called = true
				return errors.New("should not run after clearing")
			})
			setter.SetMockPayloadMutator(nil)

			if err := svc.Replay(context.Background()); err != nil {
				t.Fatalf("Replay failed after clearing mutator: %v", err)
			}
			if called {
				t.Fatal("cleared mutator must not be called during Replay")
			}
		})
	}
}
