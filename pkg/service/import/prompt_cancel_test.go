package postmanimport

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Ctrl+C cancels the importer's context while it waits at the capture prompt;
// the import must return without waiting for a line to be typed.
func TestImportStopsAtCapturePromptWhenCanceled(t *testing.T) {
	collection := filepath.Join(t.TempDir(), "collection.json")
	require.NoError(t, os.WriteFile(collection, []byte(`{"item":[{"name":"ping","request":{"method":"GET","url":"https://example.com/ping"},"response":[]}]}`), 0o600))

	// A stdin nobody types into.
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	stdin := os.Stdin
	os.Stdin = reader
	t.Cleanup(func() {
		os.Stdin = stdin
		require.NoError(t, writer.Close())
		require.NoError(t, reader.Close())
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- NewPostmanImporter(ctx, zap.NewNop()).Import(collection, "") }()
	time.AfterFunc(100*time.Millisecond, cancel)

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("import still waiting at the capture prompt after cancellation")
	}
}
