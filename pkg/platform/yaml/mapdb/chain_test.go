package mapdb

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestMoveToWorkerPreservesChainSeries(t *testing.T) {
	dir := t.TempDir()
	set := "set-1"
	require.NoError(t, os.MkdirAll(filepath.Join(dir, set), 0o755))
	initial := `version: api.keploy.io/v1beta1
kind: TestMocksMapping
test_set_id: set-1
tests:
    - id: TestA
      dir: .
      mocks:
        - name: m1
          kind: Http
          timestamp: 1
        - name: m2
          kind: Http
          timestamp: 2
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, set, "mappings.yaml"), []byte(initial), 0o644))

	db := New(zap.NewNop(), dir, "")
	moved, err := db.MoveToWorker(context.Background(), set, []models.MockEntry{
		{Name: "m1", Kind: "Http", Place: "TestA", Rule: "touch@11223344", Series: "touch/-/1" + models.ChainSeriesSuffix, Optional: true, Read: true},
		{Name: "m2", Kind: "Http", Place: "TestA", Rule: "touch@11223344", Series: "touch/-/1" + models.ChainSeriesSuffix, Optional: true},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"m1", "m2"}, moved)

	got, err := db.GetMapping(context.Background(), set)
	require.NoError(t, err)
	require.Len(t, got.Worker, 2)
	for _, e := range got.Worker {
		require.True(t, models.IsChainSeries(e.Series), "worker entry %s must keep :chain series suffix", e.Name)
		require.False(t, e.Once, "worker entry %s must keep Once: false", e.Name)
		require.True(t, e.Optional, "worker entry %s must keep Optional: true", e.Name)
	}
}
