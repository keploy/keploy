package export

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestExportWithoutTestSetsHasEmptyItems(t *testing.T) {
	for _, name := range []string{"empty recording", "reports only", "directory without tests"} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.Mkdir("keploy", 0755))
			switch name {
			case "reports only":
				require.NoError(t, os.Mkdir(filepath.Join("keploy", "reports"), 0755))
			case "directory without tests":
				require.NoError(t, os.Mkdir(filepath.Join("keploy", "test-set-0"), 0755))
			}
			require.NoError(t, Export(context.Background(), zap.NewNop()))
			data, err := os.ReadFile("output.json")
			require.NoError(t, err)
			var collection map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &collection))
			require.JSONEq(t, `[]`, string(collection["item"]))
		})
	}
}
