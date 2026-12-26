package utils

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

type parsedGithubWorkflow struct {
	Jobs map[string]struct {
		Steps []struct {
			With map[string]string `yaml:"with"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func readWorkflowStepWith(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var got parsedGithubWorkflow
	require.NoError(t, yaml.Unmarshal(data, &got))
	steps := got.Jobs["e2e-test"].Steps
	require.Len(t, steps, 2)
	return steps[1].With
}

func TestGenerateGithubActions(t *testing.T) {
	t.Run("repository root preserves command YAML fidelity", func(t *testing.T) {
		for _, tt := range []struct {
			name   string
			appCmd string
		}{
			{name: "plain command", appCmd: "go run main.go"},
			{name: "colon and space", appCmd: `./app --header "X-Env: test"`},
			{name: "space and hash", appCmd: "./app --tag #1"},
			{name: "double quotes and backslash", appCmd: `sh -c "C:\app\run.exe"`},
			{name: "single quotes", appCmd: "sh -c './app'"},
			{name: "multiline", appCmd: "docker run \\\n  my-app"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				repo := t.TempDir()
				require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
				t.Chdir(repo)

				GenerateGithubActions(zap.NewNop(), tt.appCmd)

				wf := filepath.Join(repo, ".github", "workflows", "keploy.yml")
				with := readWorkflowStepWith(t, wf)
				assert.Equal(t, "./", with["working-directory"])
				assert.Equal(t, "./", with["keploy-path"])
				assert.Equal(t, tt.appCmd, with["command"])
			})
		}
	})

	t.Run("repository subfolder writes to repository root with relative paths", func(t *testing.T) {
		repo := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
		sub := filepath.Join(repo, "services", "api")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		t.Chdir(sub)

		GenerateGithubActions(zap.NewNop(), "./app --tag #1")

		rootWF := filepath.Join(repo, ".github", "workflows", "keploy.yml")
		subWF := filepath.Join(sub, ".github", "workflows", "keploy.yml")
		_, err := os.Stat(subWF)
		assert.ErrorIs(t, err, os.ErrNotExist)

		with := readWorkflowStepWith(t, rootWF)
		assert.Equal(t, "./services/api", with["working-directory"])
		assert.Equal(t, "./services/api", with["keploy-path"])
		assert.Equal(t, "./app --tag #1", with["command"])
	})

	t.Run("repository subfolder with special characters stays valid YAML", func(t *testing.T) {
		repo := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
		sub := filepath.Join(repo, "my app", "v2 #1")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		t.Chdir(sub)

		GenerateGithubActions(zap.NewNop(), "go run .")

		rootWF := filepath.Join(repo, ".github", "workflows", "keploy.yml")
		with := readWorkflowStepWith(t, rootWF)
		assert.Equal(t, "./my app/v2 #1", with["working-directory"])
		assert.Equal(t, "./my app/v2 #1", with["keploy-path"])
		assert.Equal(t, "go run .", with["command"])
	})

	t.Run("linked git worktree writes to worktree root", func(t *testing.T) {
		parent := t.TempDir()
		wt := filepath.Join(parent, "wt-feature")
		sub := filepath.Join(wt, "cmd", "server")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: ../main/.git/worktrees/wt-feature\n"), 0o644))
		t.Chdir(sub)

		GenerateGithubActions(zap.NewNop(), "./server")

		wtWF := filepath.Join(wt, ".github", "workflows", "keploy.yml")
		with := readWorkflowStepWith(t, wtWF)
		assert.Equal(t, "./cmd/server", with["working-directory"])
		assert.Equal(t, "./cmd/server", with["keploy-path"])
		assert.Equal(t, "./server", with["command"])
	})

	t.Run("non-repository directory writes under current directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		GenerateGithubActions(zap.NewNop(), "go run main.go")

		wf := filepath.Join(dir, ".github", "workflows", "keploy.yml")
		with := readWorkflowStepWith(t, wf)
		assert.Equal(t, "./", with["working-directory"])
		assert.Equal(t, "./", with["keploy-path"])
		assert.Equal(t, "go run main.go", with["command"])
	})

	t.Run("existing workflow file at repository root is never overwritten", func(t *testing.T) {
		repo := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
		sub := filepath.Join(repo, "services", "api")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		rootWF := filepath.Join(repo, ".github", "workflows", "keploy.yml")
		require.NoError(t, os.MkdirAll(filepath.Dir(rootWF), 0o755))
		const sentinel = "name: custom-existing-workflow\n"
		require.NoError(t, os.WriteFile(rootWF, []byte(sentinel), 0o644))

		// From repo root.
		t.Chdir(repo)
		GenerateGithubActions(zap.NewNop(), "go run main.go")
		got, err := os.ReadFile(rootWF)
		require.NoError(t, err)
		assert.Equal(t, sentinel, string(got))

		// From subfolder.
		t.Chdir(sub)
		GenerateGithubActions(zap.NewNop(), "./app --other")
		got, err = os.ReadFile(rootWF)
		require.NoError(t, err)
		assert.Equal(t, sentinel, string(got))
	})
}
