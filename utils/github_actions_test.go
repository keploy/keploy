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

// TestGenerateGithubActions reads the generated file back as YAML from the
// place GitHub looks for it: the top folder of the repository, or the folder
// keploy runs in outside one.
func TestGenerateGithubActions(t *testing.T) {
	workflow := filepath.Join(".github", "workflows", "keploy.yml")

	for _, tt := range []struct {
		name   string
		repo   string // the folder that holds .git, "" for none
		dir    string // the folder keploy runs in
		appCmd string
		// wantTop is the folder that gets .github/workflows.
		wantTop     string
		wantWorkDir string
	}{
		{name: "plain command", wantWorkDir: "./", appCmd: "go run main.go"},
		{name: "colon and space", wantWorkDir: "./", appCmd: `./app --header "X-Env: test"`},
		{name: "space and hash", wantWorkDir: "./", appCmd: "./app --tag #1"},
		{name: "double quotes and backslash", wantWorkDir: "./", appCmd: `sh -c "C:\app\run.exe"`},
		{name: "single quotes", wantWorkDir: "./", appCmd: "sh -c './app'"},
		{name: "several lines", wantWorkDir: "./", appCmd: "docker run \\\n  my-app"},
		{name: "top of a repository", repo: ".", appCmd: "./app", wantWorkDir: "./"},
		{name: "subfolder of a repository", repo: ".", dir: "services/api", appCmd: "./app", wantWorkDir: "./services/api"},
		{name: "subfolder with yaml characters", repo: ".", dir: "services/a #1", appCmd: "./app", wantWorkDir: "./services/a #1"},
		{name: "repository inside a repository", repo: "vendor/lib", dir: "vendor/lib/cmd", appCmd: "./app", wantTop: "vendor/lib", wantWorkDir: "./cmd"},
		{name: "subfolder outside a repository", dir: "services/api", appCmd: "./app", wantTop: "services/api", wantWorkDir: "./"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, tt.dir), 0o755))
			if tt.repo != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(root, tt.repo, ".git"), 0o755))
			}
			t.Chdir(filepath.Join(root, tt.dir))

			GenerateGithubActions(zap.NewNop(), tt.appCmd)

			data, err := os.ReadFile(filepath.Join(root, tt.wantTop, workflow))
			require.NoError(t, err)
			var got struct {
				Jobs map[string]struct {
					Steps []struct {
						With map[string]string `yaml:"with"`
					} `yaml:"steps"`
				} `yaml:"jobs"`
			}
			require.NoError(t, yaml.Unmarshal(data, &got))
			steps := got.Jobs["e2e-test"].Steps
			require.Len(t, steps, 2)
			with := steps[1].With
			assert.Truef(t, with["command"] == tt.appCmd, "got %q, want %q", with["command"], tt.appCmd)
			assert.Truef(t, with["working-directory"] == tt.wantWorkDir, "got %q, want %q", with["working-directory"], tt.wantWorkDir)
			// The action reads it from inside working-directory.
			assert.Truef(t, with["keploy-path"] == "./", "got %q, want %q", with["keploy-path"], "./")
		})
	}

	t.Run("an existing workflow is kept", func(t *testing.T) {
		t.Chdir(t.TempDir())
		require.NoError(t, os.MkdirAll(filepath.Dir(workflow), 0o755))
		require.NoError(t, os.WriteFile(workflow, []byte("name: mine\n"), 0o644))

		GenerateGithubActions(zap.NewNop(), "go run main.go")

		got, err := os.ReadFile(workflow)
		require.NoError(t, err)
		assert.Truef(t, string(got) == "name: mine\n", "got %q, want %q", got, "name: mine\n")
	})
}
