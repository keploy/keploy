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
// place GitHub looks for it, under the folder keploy runs in.
func TestGenerateGithubActions(t *testing.T) {
	workflow := filepath.Join(".github", "workflows", "keploy.yml")

	for _, tt := range []struct {
		name   string
		appCmd string
	}{
		{name: "plain command", appCmd: "go run main.go"},
		{name: "colon and space", appCmd: `./app --header "X-Env: test"`},
		{name: "space and hash", appCmd: "./app --tag #1"},
		{name: "double quotes and backslash", appCmd: `sh -c "C:\app\run.exe"`},
		{name: "single quotes", appCmd: "sh -c './app'"},
		{name: "several lines", appCmd: "docker run \\\n  my-app"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			GenerateGithubActions(zap.NewNop(), tt.appCmd)

			data, err := os.ReadFile(workflow)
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
			assert.Truef(t, steps[1].With["command"] == tt.appCmd, "got %q, want %q", steps[1].With["command"], tt.appCmd)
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
